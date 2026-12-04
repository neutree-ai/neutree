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
		{EndpointRouteTranslator{}, "/workspace/ws/endpoint/模型", ep},
		{ExternalEndpointRouteTranslator{}, "/workspace/ws/external-endpoint/模型", ee},
	} {
		t.Run(tc.translator.Kind(), func(t *testing.T) {
			store := &state.Store{}
			require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{})))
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
			if tc.object == ep {
				ep.Spec.DeploymentOptions = map[string]any{"scheduler": map[string]any{"type": "kv_aware"}}
				apply(ep)
				require.Equal(t, "kv_aware", store.Config().Routes[tc.key].RoutingLogic)
			}
			apply(nil)
			require.NotContains(t, store.Config().Routes, tc.key)
		})
	}
}

func TestExternalEndpointProtocolAnnotations(t *testing.T) {
	const key = "/workspace/ws/external-endpoint/ee"
	const chat = "openai.chat"
	const messages = "anthropic.messages"
	entries := []v1.ExternalEndpointUpstreamEntry{{ModelMapping: map[string]string{"alias": "backend"}}}
	legacy := &v1.ExternalEndpointSpec{Upstreams: entries}
	explicit := &v1.ExternalEndpointSpec{Upstreams: entries, ModelRoutes: []v1.ExternalEndpointModelRoute{{Model: "virtual"}}}
	for _, tc := range []struct {
		name                                   string
		spec                                   *v1.ExternalEndpointSpec
		annotations                            map[string]string
		model, wantDefault, wantModel, wantErr string
	}{
		{name: "unconfigured", spec: legacy},
		{name: "route default", spec: explicit, annotations: map[string]string{upstreamProtocolAnnotation: chat}, wantDefault: chat, wantModel: chat},
		{name: "virtual model", spec: explicit, annotations: map[string]string{modelProtocolsAnnotation: `{"virtual":"anthropic.messages"}`, upstreamProtocolAnnotation: chat}, model: "virtual", wantDefault: chat, wantModel: messages},
		{name: "provider alias", spec: legacy, annotations: map[string]string{modelProtocolsAnnotation: `{"alias":"anthropic.messages"}`}, model: "alias", wantModel: messages},
		{name: "shadowed alias", spec: explicit, annotations: map[string]string{modelProtocolsAnnotation: `{"alias":"openai.chat"}`}, wantErr: `unknown model "alias"`},
		{name: "upstream model name", spec: legacy, annotations: map[string]string{modelProtocolsAnnotation: `{"backend":"openai.chat"}`}, wantErr: `unknown model "backend"`},
		{name: "malformed", spec: legacy, annotations: map[string]string{modelProtocolsAnnotation: `{`}, wantErr: modelProtocolsAnnotation},
		{name: "null map", spec: legacy, annotations: map[string]string{modelProtocolsAnnotation: `null`}, wantErr: "JSON object"},
		{name: "invalid model protocol", spec: legacy, annotations: map[string]string{modelProtocolsAnnotation: `{"alias":"openai.chat "}`}, wantErr: "invalid model protocol"},
		{name: "empty model key", spec: legacy, annotations: map[string]string{modelProtocolsAnnotation: `{"":"openai.chat"}`}, wantErr: "invalid model protocol"},
		{name: "invalid default protocol", spec: legacy, annotations: map[string]string{upstreamProtocolAnnotation: "openai.\nchat"}, wantErr: "invalid upstream protocol"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ee := &v1.ExternalEndpoint{Metadata: &v1.Metadata{Workspace: "ws", Name: "ee", Annotations: tc.annotations}, Spec: tc.spec}
			events, err := (ExternalEndpointRouteTranslator{}).Translate(context.Background(), ResourceChange{Key: key, Object: ee})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, events)
				return
			}
			require.NoError(t, err)
			require.Len(t, events, 1)
			if tc.annotations == nil {
				require.Equal(t, state.RouteUpsertEvent(key, state.Route{}), events[0])
			}
			var store state.Store
			require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{})))
			require.NoError(t, store.Apply(events[0]))
			require.Contains(t, store.Config().Routes, key)
			route := store.Config().Routes[key]
			require.Equal(t, tc.wantDefault, route.ProtocolFor("other"))
			require.Equal(t, tc.wantModel, route.ProtocolFor(tc.model))
		})
	}
}
