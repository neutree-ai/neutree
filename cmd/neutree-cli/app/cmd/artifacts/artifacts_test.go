package artifacts

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/cmd/neutree-cli/app/cmd/global"
)

func useServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()

	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	global.ServerURL, global.APIKey = server.URL, "sk_test"
	t.Cleanup(func() { global.ServerURL, global.APIKey = "", "" })
}

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var out bytes.Buffer

	cmd := NewArtifactsCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(args)

	err := cmd.Execute()

	return out.String(), err
}

func TestJobArtifactsList(t *testing.T) {
	useServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/jobs/team-a/hello/artifacts", r.URL.Path)
		_, _ = w.Write([]byte(`[{"name":"result.json","content_type":"application/json","size":12,"sha256":"ab","updated_at":"t1"}]`))
	})

	out, err := run(t, "job", "hello", "-w", "team-a")
	require.NoError(t, err)
	assert.Contains(t, out, "NAME")
	assert.Contains(t, out, "result.json")
	assert.Contains(t, out, "application/json")

	out, err = run(t, "job", "hello", "-w", "team-a", "-o", "json")
	require.NoError(t, err)
	assert.Contains(t, out, `"sha256": "ab"`)
}

func TestJobArtifactsDownload(t *testing.T) {
	useServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/jobs/default/hello/artifacts/result.json", r.URL.Path)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	out, err := run(t, "job", "hello", "result.json", "-f", "-")
	require.NoError(t, err)
	assert.Equal(t, `{"ok":true}`, out)

	path := filepath.Join(t.TempDir(), "saved.json")
	_, err = run(t, "job", "hello", "result.json", "-f", path)
	require.NoError(t, err)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, `{"ok":true}`, string(got))
}

func TestJobArtifactsDownloadDefaultsToFileName(t *testing.T) {
	useServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("data")) })

	wd, err := os.Getwd()
	require.NoError(t, err)

	dir := t.TempDir()
	require.NoError(t, os.Chdir(dir))
	t.Cleanup(func() { _ = os.Chdir(wd) })

	_, err = run(t, "job", "hello", "rows.csv")
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dir, "rows.csv"))
	require.NoError(t, err)
	assert.Equal(t, "data", string(got))
}

func TestJobArtifactsServerError(t *testing.T) {
	useServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"artifact not found"}`))
	})

	path := filepath.Join(t.TempDir(), "out")
	_, err := run(t, "job", "hello", "missing.json", "-f", path)
	require.ErrorContains(t, err, "artifact not found")

	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr), "a failed download must not leave a file")
}

func TestJobArtifactsRejectsOutputFormat(t *testing.T) {
	_, err := run(t, "job", "hello", "-o", "yaml")
	require.ErrorContains(t, err, "--output")
}
