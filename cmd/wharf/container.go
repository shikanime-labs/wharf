package main

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

type ContainerOption func(*containerOptions)

type containerOptions struct {
	keychain  authn.Keychain
	transport http.RoundTripper
	remote    []remote.Option
}

type ContainerClient struct {
	keychain  authn.Keychain
	transport http.RoundTripper
	remote    []remote.Option
}

func WithContainerKeychain(kc authn.Keychain) ContainerOption {
	return func(o *containerOptions) {
		o.keychain = kc
		o.remote = append(o.remote, remote.WithAuthFromKeychain(kc))
	}
}

func WithContainerTransport(t http.RoundTripper) ContainerOption {
	return func(o *containerOptions) {
		o.transport = t
		o.remote = append(o.remote, remote.WithTransport(t))
	}
}

func WithContainerRemoteOption(opt remote.Option) ContainerOption {
	return func(o *containerOptions) {
		o.remote = append(o.remote, opt)
	}
}

func makeContainerOptions(opts ...ContainerOption) *containerOptions {
	o := &containerOptions{
		keychain:  authn.DefaultKeychain,
		transport: http.DefaultTransport,
	}
	o.remote = append(o.remote, remote.WithAuthFromKeychain(o.keychain))
	o.remote = append(o.remote, remote.WithTransport(o.transport))
	for _, opt := range opts {
		opt(o)
	}
	return o
}

func NewContainerClient(_ context.Context, opts ...ContainerOption) *ContainerClient {
	o := makeContainerOptions(opts...)
	return &ContainerClient{
		keychain:  o.keychain,
		transport: o.transport,
		remote:    o.remote,
	}
}

func (c *ContainerClient) CheckPushPermission(ref name.Reference) error {
	if err := remote.CheckPushPermission(ref, c.keychain, c.transport); err != nil {
		return fmt.Errorf("check push permission failed: %w", err)
	}
	return nil
}

// PushImage pushes a nix-built image tarball straight to the registry.
// It reads the tarball from disk and never touches the docker daemon — the
// daemon load/tag step was redundant (the tarball is already complete) and
// broke on docker 28's load-output parsing.
func (c *ContainerClient) PushImage(ref name.Reference, path string) error {
	img, err := tarball.Image(gzipPathOpener(path), nil)
	if err != nil {
		return fmt.Errorf("load image from tarball failed: %w", err)
	}
	if err := remote.Write(ref, img, c.remote...); err != nil {
		return fmt.Errorf("push image failed: %w", err)
	}
	return nil
}

// LoadImage loads a nix-built image tarball into the local Docker daemon under
// ref, so that Skaffold can use an image it doesn't push. A host without the
// docker CLI only gets the build.
func (c *ContainerClient) LoadImage(ctx context.Context, ref name.Reference, path string) error {
	docker, err := exec.LookPath("docker")
	if errors.Is(err, exec.ErrNotFound) {
		slog.WarnContext(ctx, "docker not found, image is not loaded", "ref", ref.Name())
		return nil
	}
	if err != nil {
		return fmt.Errorf("find docker failed: %w", err)
	}
	img, err := tarball.Image(gzipPathOpener(path), nil)
	if err != nil {
		return fmt.Errorf("load image from tarball failed: %w", err)
	}
	pr, pw := io.Pipe()
	written := make(chan error, 1)
	go func() {
		err := tarball.Write(ref, img, pw)
		_ = pw.CloseWithError(err)
		written <- err
	}()
	cmd := exec.CommandContext(ctx, docker, "load", "--quiet")
	cmd.Stdin = pr
	out, err := cmd.CombinedOutput()
	_ = pr.Close()
	writeErr := <-written
	if writeErr != nil && !errors.Is(writeErr, io.ErrClosedPipe) {
		return fmt.Errorf("write image tarball failed: %w", writeErr)
	}
	if err != nil {
		return fmt.Errorf("docker load failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CheckHead reports whether the tag exists in the registry. A miss — including any
// registry error — surfaces as a nil error with a zero descriptor removed:
// callers only need the boolean-free form, so the error carries the miss.
func (c *ContainerClient) CheckHead(tag name.Tag) error {
	if _, err := remote.Head(tag, c.remote...); err != nil {
		// 404 (and any registry that won't answer HEAD) falls through to a
		// normal push — a probe failure must never fail the build.
		return err
	}
	return nil
}

// RetagPlatformImage copies an existing cache-tagged image onto the platform
// tag without uploading any layers: it re-points the manifest by descriptor.
func (c *ContainerClient) RetagPlatformImage(
	src name.Tag,
	dst name.Reference,
	p *v1.Platform,
) (mutate.IndexAddendum, error) {
	img, err := remote.Image(src, c.remote...)
	if err != nil {
		return mutate.IndexAddendum{}, fmt.Errorf("fetch cached image failed: %w", err)
	}
	if err := remote.Write(dst, img, c.remote...); err != nil {
		return mutate.IndexAddendum{}, fmt.Errorf("push image failed: %w", err)
	}
	return mutate.IndexAddendum{
		Add:        img,
		Descriptor: v1.Descriptor{Platform: p},
	}, nil
}

// RetagImage copies an existing cache-tagged image onto the target tag.
func (c *ContainerClient) RetagImage(src name.Tag, dst name.Reference) error {
	img, err := remote.Image(src, c.remote...)
	if err != nil {
		return fmt.Errorf("fetch cached image failed: %w", err)
	}
	if err := remote.Write(dst, img, c.remote...); err != nil {
		return fmt.Errorf("push image failed: %w", err)
	}
	return nil
}

func (c *ContainerClient) PushPlatformImage(
	ref name.Reference,
	p *v1.Platform,
	path string,
	cacheTag *name.Tag,
) (mutate.IndexAddendum, error) {
	img, err := tarball.Image(gzipPathOpener(path), nil)
	if err != nil {
		return mutate.IndexAddendum{}, fmt.Errorf("load image from tarball failed: %w", err)
	}
	if err := remote.Write(ref, img, c.remote...); err != nil {
		return mutate.IndexAddendum{}, fmt.Errorf("push image failed: %w", err)
	}
	// The layers are on the registry now; the cache tag is the same manifest
	// under another name — one extra PUT, no fetch.
	if cacheTag != nil {
		if err := remote.Write(*cacheTag, img, c.remote...); err != nil {
			return mutate.IndexAddendum{}, fmt.Errorf("seed cache tag failed: %w", err)
		}
	}
	return mutate.IndexAddendum{
		Add:        img,
		Descriptor: v1.Descriptor{Platform: p},
	}, nil
}

func (c *ContainerClient) PushManifest(
	ref name.Reference,
	adds []mutate.IndexAddendum,
) error {
	if err := remote.WriteIndex(
		ref,
		mutate.AppendManifests(empty.Index, adds...),
		c.remote...,
	); err != nil {
		return fmt.Errorf("push manifest failed: %w", err)
	}
	return nil
}

func gzipPathOpener(path string, opts ...StreamOption) tarball.Opener {
	return func() (io.ReadCloser, error) {
		// streamLayeredImage output is an executable wrapper that writes the
		// image tarball to stdout (it execs dockerTools' `stream` helper).
		// Opening it as a file yields garbage → "unexpected EOF" at
		// tarball.Image. Run it and stream stdout instead.
		if fi, err := os.Stat(path); err == nil && fi.Mode()&0o111 != 0 {
			cmd := exec.CommandContext(
				context.Background(),
				path,
			) //nolint:gosec // path is a nix store derivation output
			out, err := cmd.StdoutPipe()
			if err != nil {
				return nil, err
			}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			op := &streamOpener{cmd: cmd, stderr: &stderr, exitGrace: defaultStreamExitGrace}
			for _, opt := range opts {
				opt(op)
			}
			cmd.WaitDelay = op.exitGrace
			op.ReadCloser = out
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			return op, nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		if strings.HasSuffix(path, ".tar.gz") {
			gr, err := gzip.NewReader(f)
			if err != nil {
				_ = f.Close()
				return nil, err
			}
			return &gzipReadCloser{Reader: gr, file: f}, nil
		}
		return f, nil
	}
}

// defaultStreamExitGrace bounds how long streamOpener.Close waits for the
// wrapper to exit once its stdout pipe is closed.
const defaultStreamExitGrace = 5 * time.Second

// StreamOption customizes the wrapper stream opener.
type StreamOption func(*streamOpener)

// WithExitGrace bounds how long Close waits for the wrapper to exit once its
// stdout pipe is closed.
func WithExitGrace(d time.Duration) StreamOption {
	return func(s *streamOpener) { s.exitGrace = d }
}

// streamOpener wraps a command's stdout pipe. Close closes the pipe before
// waiting, so a wrapper still writing fails with EPIPE instead of blocking on a
// full pipe; only a stream read to EOF reports the exit status, so a truncated
// stream (non-zero exit) surfaces as an error instead of a silent EOF.
type streamOpener struct {
	io.ReadCloser
	cmd       *exec.Cmd
	stderr    *strings.Builder
	eof       atomic.Bool
	exitGrace time.Duration
}

func (c *streamOpener) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if err == io.EOF {
		c.eof.Store(true)
	}
	return n, err
}

func (c *streamOpener) Close() error {
	_ = c.ReadCloser.Close()
	kill := time.AfterFunc(c.exitGrace, func() { _ = c.cmd.Process.Kill() })
	defer kill.Stop()
	err := c.cmd.Wait()
	if err != nil && c.eof.Load() {
		msg := strings.TrimSpace(c.stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

type gzipReadCloser struct {
	*gzip.Reader
	file *os.File
}

func (g *gzipReadCloser) Close() error {
	if err := g.Reader.Close(); err != nil {
		return err
	}
	return g.file.Close()
}
