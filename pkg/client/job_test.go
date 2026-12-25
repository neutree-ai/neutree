package client

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestJobsLogs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/jobs/default/hello/logs", r.URL.Path)
		require.Equal(t, "api-key", r.Header.Get("Authorization"))

		if r.URL.Query().Get("tail_lines") == "" {
			_, _ = w.Write([]byte("all\n"))
			return
		}

		require.Equal(t, "10", r.URL.Query().Get("tail_lines"))
		_, _ = w.Write([]byte("tail\n"))
	}))
	defer server.Close()

	c := NewClient(server.URL, WithAPIKey("api-key"))

	for tail, want := range map[int64]string{0: "all\n", 10: "tail\n"} {
		body, err := c.Jobs.Logs("default", "hello", tail)
		require.NoError(t, err)

		got, err := io.ReadAll(body)
		require.NoError(t, err)
		require.NoError(t, body.Close())
		require.Equal(t, want, string(got))
	}
}

func TestJobsLogsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"job not found"}`))
	}))
	defer server.Close()

	_, err := NewClient(server.URL).Jobs.Logs("default", "missing", 0)
	require.True(t, HasStatus(err, http.StatusNotFound))
	require.Contains(t, err.Error(), "job not found")
}

func TestJobsListArtifacts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/jobs/default/hello/artifacts", r.URL.Path)
		require.Equal(t, "api-key", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`[{"name":"result.json","content_type":"application/json","size":12,"sha256":"ab"}]`))
	}))
	defer server.Close()

	got, err := NewClient(server.URL, WithAPIKey("api-key")).Jobs.ListArtifacts("default", "hello")
	require.NoError(t, err)
	require.Equal(t, []v1.JobArtifact{{Name: "result.json", ContentType: "application/json", Size: 12, SHA256: "ab"}}, got)
}

func TestJobsDownloadArtifact(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/jobs/default/hello/artifacts/result.json" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"artifact not found"}`))

			return
		}

		_, _ = w.Write([]byte("content"))
	}))
	defer server.Close()

	c := NewClient(server.URL)

	body, err := c.Jobs.DownloadArtifact("default", "hello", "result.json")
	require.NoError(t, err)

	got, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, "content", string(got))

	_, err = c.Jobs.DownloadArtifact("default", "hello", "missing.json")
	require.True(t, HasStatus(err, http.StatusNotFound))
	require.Contains(t, err.Error(), "artifact not found")
}
