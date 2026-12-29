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

func TestConfigSnapshot(t *testing.T) {
	const good = `{"supported_protocols":["anthropic.messages"]}`
	const invalid = `{"model_defaults":{"m":{"stream":true}}}`
	const policy = `{"request":[{"id":"guard","url":"https://guard.example"}]}`
	const bad = `{"request":[{"id":"guard","url":"invalid","credential":"private"}]}`
	live := configKey{"route", "live"}
	guard := configKey{"policy", "global"}
	rejected := 0
	src := PostgRESTConfigSource{OnReject: func() { rejected++ }}
	raw := map[configKey]string{live: good, guard: bad, {"route", "removed"}: good}
	first := src.snapshot("", raw, nil, state.ConfigSnapshot{})
	require.True(t, first.Policies["global"].Invalid)
	require.Equal(t, 1, rejected)

	changed := map[configKey]string{live: invalid, guard: bad, {"route", "new"}: good}
	next := src.snapshot("", changed, raw, first)
	require.Equal(t, 1, rejected)
	require.NotContains(t, next.Routes, "removed")
	for _, key := range []string{"live", "new"} {
		require.Equal(t, []string{"anthropic.messages"}, next.Routes[key].SupportedProtocols)
	}

	fixed := map[configKey]string{guard: policy}
	restored := src.snapshot("", fixed, changed, next)
	require.Len(t, restored.Policies["global"].Request, 1)
	invalidAgain := src.snapshot("", map[configKey]string{guard: bad}, fixed, restored)
	require.Len(t, invalidAgain.Policies["global"].Request, 1)
	deleted := src.snapshot("", nil, map[configKey]string{guard: bad}, invalidAgain)
	require.Empty(t, deleted.Policies)
	kept := src.snapshot("", raw, fixed, restored)
	require.Equal(t, 2, rejected)
	require.Equal(t, restored.Policies, kept.Policies)
	require.Empty(t, src.snapshot("", nil, raw, kept).Policies)
}

func TestInvalidPolicyScopeDoesNotBecomeGlobalFailure(t *testing.T) {
	rejected := 0
	src := PostgRESTConfigSource{OnReject: func() { rejected++ }}
	badKey := configKey{policyResource, "workspcae:a"}
	next := src.snapshot("", map[configKey]string{badKey: `{"request":[]}`}, nil, state.ConfigSnapshot{})
	require.Empty(t, next.Policies)
	require.Equal(t, 1, rejected)
}

func TestIncompleteRouteRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "0-0/2")
		io.WriteString(w, `[{"key":"only","payload":{}}]`)
	}))
	defer server.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	_, err = readEntries(server.Client(), req)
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
	_, err = readEntries(server.Client(), req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	require.NoError(t, err)
	rows, err := readEntries(server.Client(), req)
	require.NoError(t, err)
	require.Empty(t, rows)
}

func TestPostgRESTConfigRejectsStaticEntries(t *testing.T) {
	for _, cfg := range []state.ConfigSnapshot{
		{Routes: map[string]state.Route{"static": {}}},
		{Policies: map[string]state.PolicyChain{"global": {}}},
	} {
		src := PostgRESTConfigSource{Base: StaticConfigSource{Config: cfg}}
		require.ErrorContains(t, src.Run(t.Context(), nil), "cannot be combined")
	}
}
