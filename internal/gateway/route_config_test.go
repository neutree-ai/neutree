package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kong/go-kong/kong"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/pkg/storage"
)

func TestRouteConfigRPC(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var params map[string]json.RawMessage
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" || json.NewDecoder(r.Body).Decode(&params) != nil || string(params["p_resource"]) != `"route"` || string(params["p_key"]) != `"model"` {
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
			_, _ = w.Write([]byte(`{"code":"502","message":"bad gateway"}`))
		default:
			t.Errorf("unexpected RPC %s", r.URL.Path)
		}
	}))
	defer server.Close()

	store, err := storage.New(storage.Options{AccessURL: server.URL, Scheme: "api", JwtSecret: "test-secret"})
	require.NoError(t, err)
	gw, err := newKong(GatewayOptions{AdminUrl: server.URL, Storage: store})
	require.NoError(t, err)
	k := gw.(*Kong)
	require.NoError(t, k.upsertRouteConfig("model", state.Route{ModelProtocols: map[string][]string{"alias": {"anthropic.messages"}}}))
	require.ErrorIs(t, k.deleteRouteConfig("model", false, nil), ErrConfigPersist)
}

func TestKongPublishesRouteModelDefaults(t *testing.T) {
	var pushed kong.Configuration
	server := fakeKongForExternalEndpoint(t, &pushed)
	defer server.Close()
	var payloads []json.RawMessage
	ee := testExternalEndpoint(externalUpstream("https://api.example.com/v1", map[string]string{"alias": "engine"}))
	key := getExternalEndpointRoutePath(ee)
	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var update struct {
			Key     string          `json:"p_key"`
			Payload json.RawMessage `json:"p_payload"`
		}
		if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
			t.Error(err)
		}
		if update.Key != key || r.URL.Path != "/rpc/upsert_gateway_config_entry" {
			t.Errorf("unexpected route update: %s %q", r.URL.Path, update.Key)
		}
		payloads = append(payloads, update.Payload)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer rpc.Close()
	store, err := storage.New(storage.Options{AccessURL: rpc.URL, Scheme: "api", JwtSecret: "test-secret"})
	require.NoError(t, err)
	k, err := newKong(GatewayOptions{AdminUrl: server.URL, Storage: store})
	require.NoError(t, err)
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
	require.Len(t, payloads, 1)
	var route state.Route
	require.NoError(t, json.Unmarshal(payloads[0], &route))
	require.Equal(t, []string{v1.ProtocolOpenAIChat}, route.ProtocolsFor("alias"))
	require.Equal(t, ee.Spec.ModelRoutes[0].DefaultParameters, route.ModelDefaults["alias"])

	ee.Spec.ModelRoutes[0].DefaultParameters = nil
	_, err = k.SyncExternalEndpoint(ee)
	require.NoError(t, err)
	require.Len(t, payloads, 2)
	var cleared map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payloads[1], &cleared))
	require.Contains(t, cleared, "model_protocols")
	require.NotContains(t, cleared, "model_defaults")
}
