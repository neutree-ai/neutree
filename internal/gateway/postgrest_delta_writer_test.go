package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kong/go-kong/kong"
	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/stretchr/testify/require"
	"go.openly.dev/pointy"
)

type recordingDeltas struct {
	events []event.Event
	err    error
}

func (w *recordingDeltas) Append(_ context.Context, es []event.Event) (int64, error) {
	w.events = append(w.events, es...)
	return 0, w.err
}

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

func TestKongPublishesRouteModelDefaults(t *testing.T) {
	var pushed kong.Configuration
	server := fakeKongForExternalEndpoint(t, &pushed)
	defer server.Close()
	client, err := kong.NewClient(pointy.String(server.URL), server.Client())
	require.NoError(t, err)

	writer := &recordingDeltas{}
	k := &Kong{kongClient: client, deltas: writer}
	ee := testExternalEndpoint(externalUpstream("https://api.example.com/v1", map[string]string{"alias": "engine"}))
	ee.Spec.Upstreams[0].Name = "provider-1"
	ee.Spec.ModelRoutes = []v1.ExternalEndpointModelRoute{{
		Model:   "alias",
		Targets: []v1.ExternalEndpointModelRouteTarget{{Upstream: "provider-1", UpstreamModel: "engine"}},
		DefaultParameters: map[string]json.RawMessage{
			"temperature":      json.RawMessage(`0.7`),
			"reasoning_effort": json.RawMessage(`"medium"`),
		},
	}}

	_, err = k.SyncExternalEndpoint(ee)
	require.NoError(t, err)
	require.Equal(t, []event.Event{state.RouteUpsertEvent(getExternalEndpointRoutePath(ee), state.Route{
		ModelProtocols: map[string][]string{"alias": {v1.ProtocolOpenAIChat}},
		ModelDefaults: map[string]map[string]json.RawMessage{
			"alias": {
				"temperature":      json.RawMessage(`0.7`),
				"reasoning_effort": json.RawMessage(`"medium"`),
			},
		},
	})}, writer.events)
}
