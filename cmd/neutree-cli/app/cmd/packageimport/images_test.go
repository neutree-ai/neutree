package packageimport

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/component"
	"github.com/neutree-ai/neutree/internal/util"
)

const testPackageImage = "neutree/llm-bench:" + component.LLMBench

func writeTestPackage(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "package.tar.gz")
	file, err := os.Create(path)
	require.NoError(t, err)

	compressed := gzip.NewWriter(file)
	archive := tar.NewWriter(compressed)

	for _, entry := range [][2]string{
		{"manifest.yaml", `manifest_version: "1.0"
metadata:
  version: "` + component.LLMBench + `"
images:
  - image_name: "neutree/llm-bench"
    tag: "` + component.LLMBench + `"
    image_file: "images/all-images.tar"
`},
		{"images/all-images.tar", "image data"},
	} {
		require.NoError(t, archive.WriteHeader(&tar.Header{Name: entry[0], Mode: 0o644, Size: int64(len(entry[1]))}))
		_, err = archive.Write([]byte(entry[1]))
		require.NoError(t, err)
	}

	require.NoError(t, archive.Close())
	require.NoError(t, compressed.Close())
	require.NoError(t, file.Close())

	return path
}

// startTestDocker makes the test use a Docker daemon that records its calls.
func startTestDocker(t *testing.T) *[]string {
	t.Helper()

	calls := &[]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			w.Header().Set("Api-Version", "1.47")
			return
		}

		path := r.URL.Path[strings.Index(r.URL.Path, "/images/"):]

		switch {
		case path == "/images/load":
			body, _ := io.ReadAll(r.Body)
			*calls = append(*calls, "load "+string(body))
		case strings.HasSuffix(path, "/tag"):
			*calls = append(*calls, "tag "+strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/tag")+
				" as "+r.URL.Query().Get("repo")+":"+r.URL.Query().Get("tag"))
			w.WriteHeader(http.StatusCreated)
		case strings.HasSuffix(path, "/push"):
			*calls = append(*calls, "push "+strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/push")+
				":"+r.URL.Query().Get("tag"))
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+server.Listener.Addr().String())
	t.Setenv("DOCKER_TLS_VERIFY", "")
	t.Setenv("DOCKER_CERT_PATH", "")
	t.Setenv("DOCKER_API_VERSION", "")

	return calls
}

func runImport(args ...string) error {
	cmd := NewImportCmd()
	cmd.SilenceUsage = true
	cmd.SetArgs(args)

	return cmd.Execute()
}

func TestImageImportCommands(t *testing.T) {
	path := writeTestPackage(t)

	for command, kind := range map[string]string{"cluster": "cluster", "controlplane": "control plane", "tool": "tool"} {
		for _, project := range []string{"", "team"} {
			t.Run(command+", project "+project, func(t *testing.T) {
				calls := startTestDocker(t)
				require.NoError(t, runImport(command, "-p", path, "--mirror-registry", "registry.example.com:5000",
					"--registry-project", project, "--registry-username", "u", "--registry-password", "p"))

				// The reference that a cluster with this registry pulls.
				prefix, err := util.GetImagePrefix(&v1.ImageRegistry{
					Spec: &v1.ImageRegistrySpec{URL: "http://registry.example.com:5000", Repository: project},
				})
				require.NoError(t, err)

				target := util.RewriteImageRef(prefix, testPackageImage)
				assert.Equal(t, []string{"load image data", "tag " + testPackageImage + " as " + target, "push " + target}, *calls)
			})
		}

		t.Run(command+", local", func(t *testing.T) {
			calls := startTestDocker(t)
			require.NoError(t, runImport(command, "-p", path, "--local"))
			assert.Equal(t, []string{"load image data"}, *calls)
		})

		t.Run(command+", errors", func(t *testing.T) {
			require.ErrorContains(t, runImport(command), `required flag(s) "package" not set`)
			require.ErrorContains(t, runImport(command, "-p", path), "failed to import "+kind+" package: invalid import options")
		})
	}
}
