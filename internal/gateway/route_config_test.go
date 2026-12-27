package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kong/go-kong/kong"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestRouteConfigRPC(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var params map[string]json.RawMessage
		if r.Header.Get("Authorization") != "Bearer token" || json.NewDecoder(r.Body).Decode(&params) != nil || string(params["p_resource"]) != `"route"` || string(params["p_key"]) != `"model"` {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/rpc/upsert_gateway_config_entry":
			if string(params["p_payload"]) != `{"model_protocols":{"alias":["anthropic.messages"]}}` {
				t.Error("incorrect route payload")
			}

			w.WriteHeader(http.StatusNoContent)
		case "/rpc/delete_gateway_config_entry":
			if _, ok := params["p_payload"]; ok {
				t.Error("delete must omit p_payload")
			}

			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Errorf("unexpected RPC %s", r.URL.Path)
		}
	}))
	defer server.Close()
	gw, err := newKong(GatewayOptions{AdminUrl: server.URL, QuotaAPIURL: server.URL, ServiceToken: "token"})
	require.NoError(t, err)
	k := gw.(*Kong)
	require.NoError(t, k.upsertRouteConfig("model", state.Route{ModelProtocols: map[string][]string{"alias": {"anthropic.messages"}}}))
	require.ErrorIs(t, k.deleteRouteConfig("model", false, nil), ErrConfigPersist)
}

func TestKongPublishesRouteModelDefaults(t *testing.T) {
	var pushed kong.Configuration
	server := fakeKongForExternalEndpoint(t, &pushed)
	defer server.Close()
	var got struct {
		Key   string      `json:"p_key"`
		Route state.Route `json:"p_payload"`
	}
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer rpc.Close()
	k, err := newKong(GatewayOptions{AdminUrl: server.URL, QuotaAPIURL: rpc.URL, ServiceToken: "token"})
	require.NoError(t, err)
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
	require.Equal(t, getExternalEndpointRoutePath(ee), got.Key)
	require.Equal(t, []string{v1.ProtocolOpenAIChat}, got.Route.ProtocolsFor("alias"))
	require.Equal(t, ee.Spec.ModelRoutes[0].DefaultParameters, got.Route.ModelDefaults["alias"])
}
