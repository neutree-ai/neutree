package gateway

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/kong/go-kong/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.openly.dev/pointy"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

type recordingDeltas struct {
	events []event.Event
	err    error
}

func (w *recordingDeltas) Append(_ context.Context, es []event.Event) (int64, error) {
	w.events = append(w.events, es...)
	return 0, w.err
}
func (*recordingDeltas) Close() error { return nil }

func TestKongPublishesRouteDeltas(t *testing.T) {
	var pushed kong.Configuration
	server := fakeKongForExternalEndpoint(t, &pushed)
	defer server.Close()
	client, err := kong.NewClient(pointy.String(server.URL), server.Client())
	require.NoError(t, err)
	s := storagemocks.NewMockStorage(t)
	s.On("ListCluster", mock.Anything).Return([]v1.Cluster{{
		Metadata: &v1.Metadata{Name: "c1", Workspace: "ws-1"},
		Spec:     &v1.ClusterSpec{Type: v1.KubernetesClusterType},
		Status:   &v1.ClusterStatus{Phase: v1.ClusterPhaseRunning, DashboardURL: "http://router:8000"},
	}}, nil)
	writer := &recordingDeltas{}
	k := &Kong{kongClient: client, storage: s, deltas: writer}
	ee := testExternalEndpoint(externalUpstream("https://api.example.com/v1", map[string]string{"alias": "engine"}))
	key := getExternalEndpointRoutePath(ee)
	ee.Spec.Upstreams[0].Upstream.SupportedProtocols = []string{"bogus"}
	_, err = k.SyncExternalEndpoint(ee)
	require.ErrorContains(t, err, "unknown protocol")
	require.Nil(t, pushed)
	require.Empty(t, writer.events)

	ee.Spec.Upstreams[0].Upstream.SupportedProtocols = []string{v1.ProtocolOpenAIResponses, v1.ProtocolOpenAIChat}
	writer.err = assert.AnError
	statuses, err := k.SyncExternalEndpoint(ee)
	require.ErrorIs(t, err, writer.err)
	require.Len(t, statuses, 1)
	require.Equal(t, v1.ExternalEndpointUpstreamPhaseReady, statuses[0].Phase)
	require.NotEmpty(t, pushed)
	require.Equal(t, []event.Event{state.RouteUpsertEvent(key, state.Route{
		ModelProtocols: map[string][]string{"alias": {v1.ProtocolOpenAIResponses, v1.ProtocolOpenAIChat}},
	})}, writer.events)

	writer.err = nil
	ep := &v1.Endpoint{
		Metadata: ee.Metadata,
		Spec: &v1.EndpointSpec{
			Cluster: "c1",
			Model:   &v1.ModelSpec{Task: v1.TextGenerationModelTask},
		},
	}
	epKey := getEndpointRoutePath(ep)
	require.NoError(t, k.SyncEndpoint(ep))
	require.Equal(t, state.RouteUpsertEvent(epKey, state.Route{
		SupportedProtocols: []string{v1.ProtocolOpenAIChat},
	}), writer.events[1])

	require.NoError(t, k.DeleteExternalEndpoint(ee))
	require.NoError(t, k.DeleteEndpoint(ep))
	require.Equal(t, []event.Event{state.RouteDeleteEvent(key), state.RouteDeleteEvent(epKey)}, writer.events[2:])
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
