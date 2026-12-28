package packageimport

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/pkg/client"
)

const (
	testImagesManifest = `
manifest_version: "1.0"
images:
- image_name: "neutree/demo"
  tag: "v0"
  image_file: "images/demo.tar"
`
	testEnginesManifest = `
engines:
- name: demo
  engine_versions:
  - version: "v0"
`
)

// countingServer answers every request with an empty JSON list and counts them.
func countingServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var requests atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)

		_, _ = io.Copy(io.Discard, r.Body)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(server.Close)

	return server, &requests
}

// fakeDocker points the Docker client at a counting server.
func fakeDocker(t *testing.T) *atomic.Int32 {
	t.Helper()

	server, requests := countingServer(t)

	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")

	return requests
}

func writeManifest(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "manifest.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

func writeArchive(t *testing.T, manifest string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "package.tar.gz")
	file, err := os.Create(path)
	require.NoError(t, err)

	defer file.Close()

	gz := gzip.NewWriter(file)
	tw := tar.NewWriter(gz)

	for _, entry := range []struct{ name, content string }{
		{ManifestFileName, manifest},
		{"images/demo.tar", "demo"},
	} {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: entry.name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(entry.content)),
		}))

		_, err := tw.Write([]byte(entry.content))
		require.NoError(t, err)
	}

	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	return path
}

func TestImport_EnginePackageWithoutAPIClient(t *testing.T) {
	assertRejected := func(t *testing.T, path string) {
		t.Helper()

		dockerRequests := fakeDocker(t)

		_, err := NewImporter(nil).Import(context.Background(), &ImportOptions{
			PackagePath:   path,
			SkipImagePush: true,
			ExtractPath:   t.TempDir(),
		})

		require.Error(t, err)
		assert.Contains(t, err.Error(), "engines: demo")
		assert.Contains(t, err.Error(), "neutree-cli import engine")
		assert.Zero(t, dockerRequests.Load(), "no image may be loaded")
	}

	t.Run("archive", func(t *testing.T) {
		assertRejected(t, writeArchive(t, testImagesManifest+testEnginesManifest))
	})

	t.Run("standalone manifest", func(t *testing.T) {
		assertRejected(t, writeManifest(t, `manifest_version: "1.0"`+testEnginesManifest))
	})

	t.Run("standalone manifest with package_url", func(t *testing.T) {
		packageServer, downloads := countingServer(t)

		assertRejected(t, writeManifest(t, `manifest_version: "1.0"
metadata:
  package_url: "`+packageServer.URL+`/package.tar.gz"`+testEnginesManifest))
		assert.Zero(t, downloads.Load(), "the package may not be downloaded")
	})
}

func TestImport_ImagePackageWithoutAPIClient(t *testing.T) {
	dockerRequests := fakeDocker(t)

	_, err := NewImporter(nil).Import(context.Background(), &ImportOptions{
		PackagePath:   writeArchive(t, testImagesManifest),
		SkipImagePush: true,
		ExtractPath:   t.TempDir(),
	})

	require.NoError(t, err)
	assert.NotZero(t, dockerRequests.Load(), "images must be loaded")
}

func TestImport_EnginePackageWithAPIClient(t *testing.T) {
	dockerRequests := fakeDocker(t)
	apiServer, apiRequests := countingServer(t)

	result, err := NewImporter(client.NewClient(apiServer.URL)).Import(context.Background(), &ImportOptions{
		PackagePath:   writeArchive(t, testImagesManifest+testEnginesManifest),
		Workspace:     "default",
		SkipImagePush: true,
		ExtractPath:   t.TempDir(),
	})

	require.NoError(t, err)
	assert.Len(t, result.EnginesImported, 1)
	assert.NotZero(t, dockerRequests.Load(), "images must be loaded")
	assert.NotZero(t, apiRequests.Load(), "the engine must be registered")
}
