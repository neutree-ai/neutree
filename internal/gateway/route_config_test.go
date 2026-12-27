package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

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
