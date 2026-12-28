package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// TestGzipPathOpenerRunsExecutableWrapper proves the opener execs a
// streamLayeredImage wrapper (executable) and streams its stdout, rather than
// opening the wrapper file as a tarball (which yields unexpected EOF).
func TestGzipPathOpenerRunsExecutableWrapper(t *testing.T) {
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "img")
	// Wrapper that writes a known marker to stdout, proving it was executed
	// (a real streamLayeredImage wrapper emits the image tarball here).
	script := "#!/bin/sh\nprintf 'MARKER_FROM_WRAPPER'\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	rc, err := gzipPathOpener(wrapper)()
	if err != nil {
		t.Fatalf("opener returned error: %v", err)
	}
	defer closeRC(t, rc)

	buf := make([]byte, 64)
	n, err := io.ReadFull(rc, buf)
	if err != nil && err != io.ErrUnexpectedEOF {
		t.Fatalf("read wrapper stdout: %v", err)
	}
	if string(buf[:n]) != "MARKER_FROM_WRAPPER" {
		t.Fatalf("wrapper was not executed; got %q", string(buf[:n]))
	}
}

// TestGzipPathOpenerReadsPlainTar confirms non-executable files still open as a file.
func TestGzipPathOpenerReadsPlainTar(t *testing.T) {
	dir := t.TempDir()
	tarPath := filepath.Join(dir, "img.tar")
	if err := os.WriteFile(tarPath, []byte("ustar\x0000"), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, err := gzipPathOpener(tarPath)()
	if err != nil {
		t.Fatalf("opener returned error: %v", err)
	}
	defer closeRC(t, rc)
	buf := make([]byte, 8)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatalf("read plain tar: %v", err)
	}
}

// TestGzipPathOpenerClosesMidStream reproduces #155: tarball.Image peeks the
// first layer and the push closes every non-last layer once hashed or
// uploaded, so a layer above the pipe buffer leaves the wrapper blocked on a
// full pipe and Close must release it instead of waiting on the child.
func TestGzipPathOpenerClosesMidStream(t *testing.T) {
	wrapper, diffIDs := writeStreamWrapper(t, 1<<20, 1<<20)

	done := make(chan error, 1)
	go func() {
		done <- readLikePush(wrapper, diffIDs)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("streamed image with layers above the pipe buffer did not finish")
	}
}

// TestStreamOpenerCloseReportsExitStatusOnlyAfterEOF pins the Close contract:
// a wrapper that fails after its stream was drained surfaces its exit status
// and stderr, one abandoned mid-stream does not.
func TestStreamOpenerCloseReportsExitStatusOnlyAfterEOF(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		drain   bool
		wantErr string
	}{
		{
			name:    "drained",
			body:    "printf payload\necho boom >&2\nexit 3\n",
			drain:   true,
			wantErr: "exit status 3: boom",
		},
		{name: "abandoned", body: "head -c 200000 /dev/zero\necho boom >&2\nexit 3\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapper := filepath.Join(t.TempDir(), "img")
			if err := os.WriteFile(wrapper, []byte("#!/bin/sh\n"+tc.body), 0o755); err != nil {
				t.Fatal(err)
			}
			rc, err := gzipPathOpener(wrapper, WithExitGrace(200*time.Millisecond))()
			if err != nil {
				t.Fatal(err)
			}
			if tc.drain {
				_, err = io.ReadAll(rc)
			} else {
				_, err = io.ReadFull(rc, make([]byte, 16))
			}
			if err != nil {
				t.Fatal(err)
			}
			err = rc.Close()
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("Close returned %v, want nil", err)
			case tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr):
				t.Fatalf("Close returned %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// TestLoadImageTagsImageForDocker proves docker load receives the image named
// after IMAGE rather than after the tag baked in the flake.
func TestLoadImageTagsImageForDocker(t *testing.T) {
	wrapper, diffIDs := writeStreamWrapper(t, 1<<20, 1<<20)
	loaded := filepath.Join(t.TempDir(), "loaded.tar")
	writeDocker(t, fmt.Sprintf("cat > '%s'", loaded))
	tag, err := name.NewTag("ghcr.io/example/app:dev")
	if err != nil {
		t.Fatal(err)
	}

	client := NewContainerClient(context.Background())
	if err := client.LoadImage(context.Background(), tag, wrapper); err != nil {
		t.Fatalf("load image: %v", err)
	}

	img, err := tarball.ImageFromPath(loaded, &tag)
	if err != nil {
		t.Fatalf("read loaded image: %v", err)
	}
	config, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(config.RootFS.DiffIDs, diffIDs) {
		t.Fatalf("loaded layers %v, want %v", config.RootFS.DiffIDs, diffIDs)
	}
}

// TestLoadImageReportsDockerFailure covers a daemon that is down: docker exits
// before it has read the tarball.
func TestLoadImageReportsDockerFailure(t *testing.T) {
	wrapper, _ := writeStreamWrapper(t, 1<<20)
	writeDocker(t, "echo 'daemon is down' >&2; exit 1")
	tag, err := name.NewTag("ghcr.io/example/app:dev")
	if err != nil {
		t.Fatal(err)
	}

	client := NewContainerClient(context.Background())
	err = client.LoadImage(context.Background(), tag, wrapper)
	if err == nil || !strings.Contains(err.Error(), "daemon is down") {
		t.Fatalf("expected docker's error, got %v", err)
	}
}

func TestLoadImageSkipsWithoutDocker(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	tag, err := name.NewTag("ghcr.io/example/app:dev")
	if err != nil {
		t.Fatal(err)
	}

	client := NewContainerClient(context.Background())
	if err := client.LoadImage(context.Background(), tag, "/nonexistent"); err != nil {
		t.Fatalf("expected the load to be skipped, got %v", err)
	}
}

// writeDocker puts a docker stand-in that runs script first in PATH.
func writeDocker(t *testing.T, script string) {
	t.Helper()

	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// readLikePush walks the image the way remote.Write does: every layer is
// streamed for its upload and the manifest hashes them again.
func readLikePush(wrapper string, diffIDs []v1.Hash) error {
	img, err := tarball.Image(gzipPathOpener(wrapper), nil)
	if err != nil {
		return fmt.Errorf("load image: %w", err)
	}
	layers, err := img.Layers()
	if err != nil {
		return fmt.Errorf("list layers: %w", err)
	}
	if len(layers) != len(diffIDs) {
		return fmt.Errorf("got %d layers, want %d", len(layers), len(diffIDs))
	}
	for i, layer := range layers {
		got, err := layer.DiffID()
		if err != nil {
			return fmt.Errorf("diff id of layer %d: %w", i, err)
		}
		if got != diffIDs[i] {
			return fmt.Errorf("layer %d has diff id %s, want %s", i, got, diffIDs[i])
		}
		rc, err := layer.Compressed()
		if err != nil {
			return fmt.Errorf("open layer %d: %w", i, err)
		}
		_, _, err = v1.SHA256(rc)
		if cerr := rc.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fmt.Errorf("stream layer %d: %w", i, err)
		}
	}
	if _, err := img.Manifest(); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	return nil
}

// writeStreamWrapper writes a streamLayeredImage-shaped tarball — one
// <digest>/layer.tar entry per layer, then the config and manifest.json — and
// an executable wrapper that streams it to stdout.
func writeStreamWrapper(t *testing.T, sizes ...int) (string, []v1.Hash) {
	t.Helper()

	dir := t.TempDir()
	tarPath := filepath.Join(dir, "image.tar")
	f, err := os.Create(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	diffIDs := make([]v1.Hash, 0, len(sizes))
	layers := make([]string, 0, len(sizes))
	for i, size := range sizes {
		content := bytes.Repeat([]byte{byte(i + 1)}, size)
		digest, _, err := v1.SHA256(bytes.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		layers = append(layers, digest.Hex+"/layer.tar")
		writeTarEntry(t, tw, layers[i], content)
		diffIDs = append(diffIDs, digest)
	}
	config, err := json.Marshal(v1.ConfigFile{
		Architecture: "amd64",
		OS:           "linux",
		RootFS:       v1.RootFS{Type: "layers", DiffIDs: diffIDs},
	})
	if err != nil {
		t.Fatal(err)
	}
	configName, _, err := v1.SHA256(bytes.NewReader(config))
	if err != nil {
		t.Fatal(err)
	}
	writeTarEntry(t, tw, configName.Hex+".json", config)
	manifest, err := json.Marshal([]dockerManifest{{
		Config:   configName.Hex + ".json",
		RepoTags: []string{"wharf/test:latest"},
		Layers:   layers,
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeTarEntry(t, tw, "manifest.json", manifest)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	wrapper := filepath.Join(dir, "img")
	script := fmt.Sprintf("#!/bin/sh\nexec cat '%s'\n", tarPath)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper, diffIDs
}

func writeTarEntry(t *testing.T, tw *tar.Writer, entry string, content []byte) {
	t.Helper()

	if err := tw.WriteHeader(
		&tar.Header{Name: entry, Mode: 0o644, Size: int64(len(content))},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
}

type dockerManifest struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}

// closeRC discards Close errors (errcheck); a nonzero exit surfaces via the
// read, not the close.
func closeRC(t *testing.T, rc io.ReadCloser) {
	t.Helper()
	if err := rc.Close(); err != nil {
		t.Logf("close: %v", err)
	}
}
