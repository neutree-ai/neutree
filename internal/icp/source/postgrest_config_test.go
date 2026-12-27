package source

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestRouteSnapshot(t *testing.T) {
	const good = `{"supported_protocols":["anthropic.messages"]}`
	const invalid = `{"model_defaults":{"m":{"stream":true}}}`
	raw := map[string]string{"new": invalid, "live": good, "removed": good}
	first := routeSnapshot("", raw, nil, state.ConfigSnapshot{})
	require.NotContains(t, first.Routes, "new")
	changed := map[string]string{"live": invalid, "new": good}
	next := routeSnapshot("", changed, raw, first)
	require.NotContains(t, next.Routes, "removed")
	for _, key := range []string{"live", "new"} {
		require.Equal(t, []string{"anthropic.messages"}, next.Routes[key].SupportedProtocols)
	}
}

func TestIncompleteRouteRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "0-0/2")
		io.WriteString(w, `[{"key":"only","payload":{}}]`)
	}))
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	_, err = readRoutes(server.Client(), req)
	require.ErrorContains(t, err, "incomplete")
}

func TestConfigBodyTimeoutAndRecovery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "*/0")
		if r.URL.Path == "/stall" {
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		io.WriteString(w, "[]")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/stall", nil)
	require.NoError(t, err)
	_, err = readRoutes(server.Client(), req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	rows, err := readRoutes(server.Client(), req)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestPostgRESTConfigRejectsStaticRoutes(t *testing.T) {
	src := PostgRESTConfigSource{Base: StaticConfigSource{Config: state.ConfigSnapshot{Routes: map[string]state.Route{"static": {}}}}}
	require.ErrorContains(t, src.Run(t.Context(), nil), "static routes")
}
