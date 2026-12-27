package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/sync/errgroup"
)

type BuildOption func(*buildOption)

type buildOption struct {
	imageOpts []imageOption
	push      bool
}

type nixBuilderClient interface {
	BuildPlatformImage(
		context.Context,
		string,
		name.Reference,
		*v1.Platform,
		...imageOption,
	) (string, error)
	BatchBuildPlatformImages(
		context.Context,
		string,
		name.Reference,
		[]*v1.Platform,
		...imageOption,
	) ([]string, error)
}

type containerBuilderClient interface {
	CheckPushPermission(name.Reference) error
	CheckHead(name.Tag) error
	LoadImage(context.Context, name.Reference, string) error
	PushImage(name.Reference, string) error
	PushPlatformImage(name.Reference, *v1.Platform, string, *name.Tag) (mutate.IndexAddendum, error)
	RetagImage(name.Tag, name.Reference) error
	RetagPlatformImage(name.Tag, name.Reference, *v1.Platform) (mutate.IndexAddendum, error)
	PushManifest(name.Reference, []mutate.IndexAddendum) error
}

type Builder struct {
	nix       nixBuilderClient
	container containerBuilderClient
	imageOpts []imageOption
	push      bool
}

func NewBuilder(
	nix nixBuilderClient,
	container containerBuilderClient,
	opts ...BuildOption,
) *Builder {
	o := makeBuildOption(opts...)
	return &Builder{
		nix:       nix,
		container: container,
		imageOpts: o.imageOpts,
		push:      o.push,
	}
}

func WithStreamImageOption(opt imageOption) BuildOption {
	return func(o *buildOption) { o.imageOpts = append(o.imageOpts, opt) }
}

func WithPush(push bool) BuildOption {
	return func(o *buildOption) { o.push = push }
}

func makeBuildOption(opts ...BuildOption) *buildOption {
	o := &buildOption{}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

func (b *Builder) BuildAndPush(
	ctx context.Context,
	buildContext string,
	ref name.Reference,
	plats []*v1.Platform,
) error {
	ctx, span := startSpan(ctx, "nix.build",
		attribute.String("ref", ref.Name()),
		attribute.Int("platform_count", len(plats)),
		attribute.Bool("push", b.push),
	)
	defer span.End()
	if len(plats) == 0 {
		return fmt.Errorf("at least one platform is required")
	}
	if b.push {
		slog.InfoContext(ctx, "checking push permission", "ref", ref.Name())
		// CheckPushPermission is used to fail fast if the user doesn't have credentials
		// to push to the registry. This prevents running the expensive build process
		// only to fail at the end.
		// See: https://github.com/google/go-containerregistry/issues/412
		if err := b.container.CheckPushPermission(ref); err != nil {
			return err
		}
	}
	if len(plats) == 1 {
		slog.DebugContext(ctx, "build image", "ref", ref.Name(), "plat", plats[0])
		return b.buildAndPushImage(ctx, buildContext, ref, plats[0])
	}
	slog.DebugContext(ctx, "build image", "ref", ref.Name(), "plats", plats)
	return b.buildAndPushMultiplatformImage(ctx, buildContext, ref, plats)
}

// buildPlatformPath runs the nix build for one platform and returns the
// local tarball path. A push reads the tarball directly, without the docker
// daemon; the daemon only receives images that are not pushed.
func (b *Builder) buildPlatformPath(
	ctx context.Context,
	buildContext string,
	ref name.Reference,
	p *v1.Platform,
) (string, error) {
	bctx, bspan := startSpan(ctx, "nix.build.image",
		attribute.String("ref", ref.Name()),
		attribute.String("os", p.OS),
		attribute.String("arch", p.Architecture),
	)
	path, err := b.nix.BuildPlatformImage(
		bctx,
		buildContext,
		ref,
		p,
		b.imageOpts...,
	)
	bspan.End()
	if err != nil {
		return "", fmt.Errorf("build image failed: %w", err)
	}
	return path, nil
}

func (b *Builder) buildAndPushMultiplatformImage(
	ctx context.Context,
	buildContext string,
	ref name.Reference,
	ps []*v1.Platform,
) error {
	if !b.push {
		return fmt.Errorf(
			"multiplatform image build is only supported when pushing to remote registry",
		)
	}
	var adds []mutate.IndexAddendum
	var addsMu sync.Mutex
	slog.InfoContext(ctx, "build multiplatform image", "ref", ref.Name(), "platform_count", len(ps))

	// One batched nix-fast-build invocation builds every platform: a
	// single evaluation feeds parallel builds internally, so per-platform
	// nix processes can no longer race the shared eval-cache (issue #98).
	bctx, bspan := startSpan(ctx, "nix.build.batch",
		attribute.String("ref", ref.Name()),
		attribute.Int("platform_count", len(ps)),
	)
	paths, err := b.nix.BatchBuildPlatformImages(bctx, buildContext, ref, ps, b.imageOpts...)
	bspan.End()
	if err != nil {
		return fmt.Errorf("build images failed: %w", err)
	}

	wg, ctx := errgroup.WithContext(ctx)
	for i, p := range ps {
		p, path := p, paths[i]
		wg.Go(func() error {
			_, pspan := startSpan(ctx, "nix.build.platform",
				attribute.String("ref", ref.Name()),
				attribute.String("platform", formatSystemName(p)),
			)
			defer pspan.End()
			slog.InfoContext(
				ctx,
				"platform image built",
				"ref", ref.Name(),
				"platform", formatSystemName(p),
				"path", path,
			)
			platformTag, err := formatPlatformReference(ref, p)
			if err != nil {
				return fmt.Errorf("format platform reference failed: %w", err)
			}
			slog.InfoContext(
				ctx,
				"push platform image",
				"ref", ref.Name(),
				"platform", formatSystemName(p),
				"platform_ref", platformTag.Name(),
			)
			cacheTag, err := formatCacheTag(ref, path)
			if err != nil {
				return fmt.Errorf("format cache reference failed: %w", err)
			}
			hit := b.container.CheckHead(cacheTag) == nil
			var add mutate.IndexAddendum
			if hit {
				slog.InfoContext(
					ctx,
					"cache hit, retagging",
					"ref",
					ref.Name(),
					"platform",
					formatSystemName(p),
					"cache_tag",
					cacheTag.Name(),
				)
				add, err = b.container.RetagPlatformImage(cacheTag, platformTag, p)
			} else {
				add, err = b.container.PushPlatformImage(platformTag, p, path, &cacheTag)
				if err == nil {
					slog.InfoContext(ctx, "seeding cache tag", "cache_tag", cacheTag.Name())
				}
			}
			if err != nil {
				return err
			}
			slog.InfoContext(
				ctx,
				"platform image pushed",
				"ref", ref.Name(),
				"platform", formatSystemName(p),
				"platform_ref", platformTag.Name(),
			)
			addsMu.Lock()
			adds = append(adds, add)
			addsMu.Unlock()
			slog.InfoContext(
				ctx,
				"platform pipeline completed",
				"ref", ref.Name(),
				"platform", formatSystemName(p),
			)
			return nil
		})
	}
	if err := wg.Wait(); err != nil {
		return fmt.Errorf("push images failed: %w", err)
	}
	slog.InfoContext(ctx, "push manifest", "ref", ref.Name(), "platform_count", len(adds))
	if err := b.container.PushManifest(ref, adds); err != nil {
		return err
	}
	slog.InfoContext(ctx, "manifest pushed", "ref", ref.Name(), "platform_count", len(adds))
	return nil
}

func (b *Builder) buildAndPushImage(
	ctx context.Context,
	buildContext string,
	ref name.Reference,
	p *v1.Platform,
) error {
	path, err := b.buildPlatformPath(ctx, buildContext, ref, p)
	if err != nil {
		return fmt.Errorf("build flake image failed: %w", err)
	}
	if b.push {
		cacheTag, err := formatCacheTag(ref, path)
		if err != nil {
			return fmt.Errorf("format cache reference failed: %w", err)
		}
		hit := b.container.CheckHead(cacheTag) == nil
		if hit {
			slog.InfoContext(
				ctx,
				"cache hit, retagging",
				"ref",
				ref.Name(),
				"cache_tag",
				cacheTag.Name(),
			)
			return b.container.RetagImage(cacheTag, ref)
		}
		slog.DebugContext(ctx, "push image", "ref", ref.Name())
		if err := b.container.PushImage(ref, path); err != nil {
			return err
		}
		slog.InfoContext(ctx, "seeding cache tag", "cache_tag", cacheTag.Name())
		return b.container.RetagImage(cacheTag, ref)
	}
	slog.DebugContext(ctx, "load image", "ref", ref.Name())
	return b.container.LoadImage(ctx, ref, path)
}
