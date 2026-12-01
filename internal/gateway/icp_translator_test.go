package gateway

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/state"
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
		{EndpointRouteTranslator{}, "/workspace/ws/endpoint/模型", &endpointTarget{endpoint: ep, protocols: []string{v1.ProtocolOpenAIChat}}},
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
				require.Equal(t, []string{v1.ProtocolOpenAIChat}, store.Config().Routes[tc.key].SupportedProtocols)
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
	ee.Spec.ModelRoutes = []v1.ExternalEndpointModelRoute{{
		Model:             "alias",
		DefaultParameters: map[string]json.RawMessage{"temperature": json.RawMessage("0.7")},
		Targets:           []v1.ExternalEndpointModelRouteTarget{{Upstream: "primary", UpstreamModel: "engine"}, {Upstream: "offline", UpstreamModel: "other"}},
	}}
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
	require.Equal(t, "0.7", string(route.ModelDefaults["alias"]["temperature"]))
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
