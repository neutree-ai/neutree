package gateway

import (
	"context"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.openly.dev/pointy"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/state"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestTranslatedRouteLifecycle(t *testing.T) {
	meta := &v1.Metadata{Workspace: "ws", Name: "模型"}
	ep := &v1.Endpoint{Metadata: meta, Spec: &v1.EndpointSpec{}}
	ee := &v1.ExternalEndpoint{Metadata: meta}
	for _, tc := range []struct {
		translator ResourceTranslator
		key        string
		object     any
	}{
		{EndpointRouteTranslator{}, "/workspace/ws/endpoint/模型", &endpointTarget{endpoint: ep, protocols: []string{v1.ProtocolOpenAIResponses}}},
		{ExternalEndpointRouteTranslator{}, "/workspace/ws/external-endpoint/模型", &compiledExternalEndpoint{endpoint: ee, modelProtocols: map[string][]string{"alias": {v1.ProtocolAnthropicMessages}}}},
	} {
		t.Run(tc.translator.Kind(), func(t *testing.T) {
			store := &state.Store{}
			require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{Kong: "http://kong"})))
			apply := func(obj any) {
				es, err := tc.translator.Translate(context.Background(), ResourceChange{tc.translator.Kind(), tc.key, obj})
				require.NoError(t, err)
				for _, e := range es {
					require.NoError(t, store.Apply(e))
				}
			}
			apply(tc.object)
			require.Equal(t, "roundrobin", store.Config().Routes[tc.key].RoutingLogic)
			if tc.translator.Kind() == "Endpoint" {
				require.Equal(t, []string{v1.ProtocolOpenAIResponses}, store.Config().Routes[tc.key].SupportedProtocols)
				ep.Spec.DeploymentOptions = map[string]any{"scheduler": map[string]any{"type": "kv_aware"}}
				apply(tc.object)
				require.Equal(t, "kv_aware", store.Config().Routes[tc.key].RoutingLogic)
			} else {
				require.Equal(t, []string{v1.ProtocolAnthropicMessages}, store.Config().Routes[tc.key].ProtocolsFor("alias"))
			}
			apply(nil)
			require.NotContains(t, store.Config().Routes, tc.key)
		})
	}
}

func TestICPGatewayPublishesCompiledProviders(t *testing.T) {
	constructed, err := GetGateway("icp", GatewayOptions{PGDSN: "dbname=unused", AdminUrl: ":invalid"})
	require.NoError(t, err)
	require.NoError(t, constructed.Init())
	g := constructed.(*icpGateway)
	require.NoError(t, g.Close())
	writer := &recordingDeltas{}
	g.writer = writer
	g.proxyURL = "http://front"
	first := externalUpstream("https://external.example/v1", nil)
	first.Name = "primary"
	first.Auth = &v1.ExternalEndpointAuthSpec{Type: v1.ExternalEndpointAuthTypeBearer, Credential: "provider-token"}
	broken := externalUpstream("unsupported://user:secret@invalid?key=private", nil)
	broken.Name = "offline"
	ee := testExternalEndpoint(first, broken)
	ee.Spec.ModelRoutes = []v1.ExternalEndpointModelRoute{{Model: "alias", Targets: []v1.ExternalEndpointModelRouteTarget{{Upstream: "primary", UpstreamModel: "engine"}, {Upstream: "offline", UpstreamModel: "other"}}}}
	first.Upstream.SupportedProtocols = []string{v1.ProtocolAnthropicMessages, v1.ProtocolOpenAIChat}
	statuses, err := g.SyncExternalEndpoint(ee)
	require.NoError(t, err)
	require.Len(t, statuses, 2)
	require.Equal(t, v1.ExternalEndpointUpstreamPhaseFailed, statuses[1].Phase)
	require.NotContains(t, statuses[1].ErrorMessage, "secret")
	require.NotContains(t, statuses[1].ErrorMessage, "private")
	var store state.Store
	require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{})))
	require.NoError(t, store.Apply(writer.events[0]))
	key := getExternalEndpointRoutePath(ee)
	route := store.Config().Routes[key]
	require.Equal(t, "external", route.EndpointType)
	require.Equal(t, ee.Metadata.Workspace, route.Workspace)
	require.Len(t, route.ModelRoutes[0].Targets, 1)
	require.Equal(t, first.Upstream.SupportedProtocols, route.Upstreams["primary"].SupportedProtocols)
	require.Equal(t, "Bearer provider-token", route.Upstreams["primary"].AuthHeader)
	serve, err := g.GetExternalEndpointServeUrl(ee)
	require.NoError(t, err)
	require.Equal(t, "http://front"+key, serve)
	for _, invalid := range [][]string{{" bad "}, {"openai.chat", "openai.chat"}} {
		first.Upstream.SupportedProtocols = invalid
		_, err = g.SyncExternalEndpoint(ee)
		require.Error(t, err)
		require.Len(t, writer.events, 1)
	}
	require.NoError(t, g.DeleteExternalEndpoint(ee))
	require.NoError(t, store.Apply(writer.events[1]))
	require.NotContains(t, store.Config().Routes, key)
}

func TestDirectEndpointRecoversFromIncompatibleEngine(t *testing.T) {
	const targetURL = "http://router:8000/ws/ep"
	ep := &v1.Endpoint{
		Metadata: &v1.Metadata{Workspace: "ws", Name: "ep"},
		Spec:     &v1.EndpointSpec{Cluster: "c", Engine: &v1.EndpointEngineSpec{Engine: "engine", Version: "chat"}},
		Status:   &v1.EndpointStatus{Phase: v1.EndpointPhaseRUNNING},
	}
	s := storagemocks.NewMockStorage(t)
	s.On("ListCluster", mock.Anything).Return([]v1.Cluster{{
		Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.3.0"},
		Status: &v1.ClusterStatus{DashboardURL: "http://router:8000",
			ComponentStatus: map[string]*v1.ComponentStatus{v1.ComponentStatusRouterKey: {Version: "v1.3.0"}},
		},
	}}, nil)
	s.On("ListEngine", mock.Anything).Return([]v1.Engine{{Spec: &v1.EngineSpec{Versions: []*v1.EngineVersion{
		{Version: "chat"}, {Version: "responses", Capabilities: &v1.EngineCapabilities{
			SupportedProtocols: map[string][]string{v1.KubernetesClusterType: {v1.ProtocolOpenAIResponses}},
		}},
	}}}}, nil)
	writer := &recordingDeltas{}
	g := &icpGateway{store: s, writer: writer}
	var routes state.Store
	require.NoError(t, routes.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{})))
	key := getEndpointRoutePath(ep)
	apply := func() {
		t.Helper()
		require.Len(t, writer.events, 1)
		require.NoError(t, routes.Apply(writer.events[0]))
		writer.events = nil
	}
	checkTarget := func(want string) {
		t.Helper()
		require.NoError(t, g.SyncEndpoint(ep))
		apply()
		route, exists := routes.Config().Routes[key]
		require.True(t, exists)
		require.Equal(t, want, route.TargetURL)
	}

	checkTarget(targetURL)
	ep.Spec.Engine.Version = "responses"
	require.ErrorIs(t, g.SyncEndpoint(ep), ErrIncompatibleProtocols)
	require.NoError(t, g.DeleteEndpoint(ep))
	apply()
	require.NotContains(t, routes.Config().Routes, key)

	ep.Status.Phase = v1.EndpointPhaseFAILED
	require.ErrorIs(t, g.SyncEndpoint(ep), ErrIncompatibleProtocols)
	require.Empty(t, writer.events)
	require.NotContains(t, routes.Config().Routes, key)

	ep.Spec.Replicas.Num = pointy.Int(0)
	checkTarget("")
	ep.Spec.Replicas.Num = pointy.Int(1)
	ep.Spec.Engine.Version = "chat"
	checkTarget("")
	ep.Status.Phase = v1.EndpointPhaseRUNNING
	checkTarget(targetURL)
}
