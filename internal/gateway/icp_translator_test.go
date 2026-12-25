package gateway

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestTranslatedRouteProtocols(t *testing.T) {
	meta := &v1.Metadata{Workspace: "ws", Name: "模型"}
	ep := &v1.Endpoint{Metadata: meta, Spec: &v1.EndpointSpec{}}
	ee := &v1.ExternalEndpoint{Metadata: meta}
	for _, tc := range []struct {
		name       string
		translator ResourceTranslator
		key        string
		model      string
		want       string
	}{
		{
			name:       "Endpoint",
			translator: EndpointRouteTranslator{Target: &endpointTarget{endpoint: ep, protocols: []string{v1.ProtocolOpenAIChat}}},
			key:        "/workspace/ws/endpoint/模型",
			want:       v1.ProtocolOpenAIChat,
		},
		{
			name: "ExternalEndpoint",
			translator: ExternalEndpointRouteTranslator{Compiled: &compiledExternalEndpoint{
				endpoint:       ee,
				modelProtocols: map[string][]string{"alias": {v1.ProtocolAnthropicMessages}},
			}},
			key:   "/workspace/ws/external-endpoint/模型",
			model: "alias",
			want:  v1.ProtocolAnthropicMessages,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events, err := tc.translator.Translate(context.Background())
			require.NoError(t, err)
			var store state.Store
			require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{Kong: "http://kong"})))
			for _, e := range events {
				require.NoError(t, store.Apply(e))
			}
			require.Equal(t, []string{tc.want}, store.Config().Routes[tc.key].ProtocolsFor(tc.model))
		})
	}
}
