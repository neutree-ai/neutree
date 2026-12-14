package dashboard

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_GetActorLog_BuildsLogFileQuery(t *testing.T) {
	var capturedQuery map[string][]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v0/logs/file", r.URL.Path)
		capturedQuery = r.URL.Query()
		_, _ = w.Write([]byte("NEUTREE_MODEL_DOWNLOAD_START\n"))
	}))
	defer srv.Close()

	c := &Client{dashboardURL: srv.URL, client: &http.Client{}}

	got, err := c.GetActorLog("actor-1", "out", 200)

	require.NoError(t, err)
	assert.Equal(t, "NEUTREE_MODEL_DOWNLOAD_START\n", got)
	assert.Equal(t, []string{"actor-1"}, capturedQuery["actor_id"])
	assert.Equal(t, []string{"out"}, capturedQuery["suffix"])
	assert.Equal(t, []string{"text"}, capturedQuery["format"])
	assert.Equal(t, []string{"200"}, capturedQuery["lines"])
}

func TestClient_GetActorLogHeadLines_ReadsFirst200Lines(t *testing.T) {
	firstLines := "NEUTREE_MODEL_DOWNLOAD_START\n" + strings.Repeat("loading\n", 198) + "NEUTREE_MODEL_DOWNLOAD_DONE\n"

	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "-1", request.URL.Query().Get("lines"))
		_, _ = writer.Write([]byte(firstLines + "NEUTREE_MODEL_DOWNLOAD_FAILED\n"))
	}))
	defer srv.Close()

	client := &Client{dashboardURL: srv.URL, client: srv.Client()}
	got, err := client.GetActorLogHeadLines("actor-1", "out", 200)

	require.NoError(t, err)
	assert.Equal(t, firstLines, got)
}

func TestClient_GetActorLogHeadLines_PreservesUnterminatedLastLine(t *testing.T) {
	const logText = "starting\nNEUTREE_MODEL_DOWNLOAD_DONE"
	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = writer.Write([]byte(logText))
	}))
	defer srv.Close()

	client := &Client{dashboardURL: srv.URL, client: srv.Client()}
	got, err := client.GetActorLogHeadLines("actor-1", "err", 200)

	require.NoError(t, err)
	assert.Equal(t, logText, got)
}

func TestClient_GetActorLogHeadLines_StopsReadingAtLineLimit(t *testing.T) {
	const firstLine = "NEUTREE_MODEL_DOWNLOAD_DONE\n"
	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", "100")
		_, _ = writer.Write([]byte(firstLine))
	}))
	defer srv.Close()

	client := &Client{dashboardURL: srv.URL, client: srv.Client()}
	got, err := client.GetActorLogHeadLines("actor-1", "out", 1)
	require.NoError(t, err)
	assert.Equal(t, firstLine, got)

	got, err = client.GetActorLogHeadLines("actor-1", "out", 200)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Empty(t, got)
}

func TestClient_GetActorLog_NonOKStatusReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := &Client{dashboardURL: srv.URL, client: &http.Client{}}

	got, err := c.GetActorLog("actor-1", "err", 0)

	require.Error(t, err)
	assert.Empty(t, got)
	assert.Contains(t, err.Error(), "500")
}

func TestClient_GetActorLogHeadReadsFromBeginningWithLimit(t *testing.T) {
	var capturedQuery map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedQuery = r.URL.Query()
		_, _ = w.Write([]byte("startup-memory-record"))
	}))
	defer srv.Close()

	c := &Client{dashboardURL: srv.URL, client: &http.Client{}}
	got, err := c.GetActorLogHead(context.Background(), "actor-1", "out", 7)

	require.NoError(t, err)
	assert.Equal(t, "startup", got)
	assert.Equal(t, []string{"-1"}, capturedQuery["lines"])
}
