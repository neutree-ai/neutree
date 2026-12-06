package gateway

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/event"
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
					require.Equal(t, event.LaneConfig, e.Lane)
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
