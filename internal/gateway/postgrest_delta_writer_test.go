package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/stretchr/testify/require"
)

func TestPostgrestDeltaWriterAppend(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody struct {
		Deltas []map[string]any `json:"p_deltas"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("7"))
	}))
	defer server.Close()

	w, err := NewPostgrestDeltaWriter(server.URL, "token")
	require.NoError(t, err)
	rev, err := w.Append(context.Background(), []event.Event{
		state.RouteUpsertEvent("a", state.Route{SupportedProtocols: []string{"openai.chat"}}),
		state.RouteDeleteEvent("b"),
	})
	require.NoError(t, err)
	require.Equal(t, int64(7), rev)
	require.Equal(t, "/rpc/append_gateway_config_deltas", gotPath)
	require.Equal(t, "Bearer token", gotAuth)
	require.Len(t, gotBody.Deltas, 2)
	require.Equal(t, "route", gotBody.Deltas[0]["resource"])
	require.NotContains(t, gotBody.Deltas[1], "payload")
}

func TestPostgrestDeltaWriterRejectsHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()

	w, err := NewPostgrestDeltaWriter(server.URL, "token")
	require.NoError(t, err)
	_, err = w.Append(context.Background(), []event.Event{state.RouteDeleteEvent("a")})
	require.Error(t, err)
}
