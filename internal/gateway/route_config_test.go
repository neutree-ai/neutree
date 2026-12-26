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
		if r.URL.Path != "/rpc/set_gateway_config_entry" || r.Header.Get("Authorization") != "Bearer token" || json.NewDecoder(r.Body).Decode(&params) != nil || string(params["p_resource"]) != `"route"` || string(params["p_key"]) != `"model"` {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch string(params["p_payload"]) {
		case `{"model_protocols":{"alias":["anthropic.messages"]}}`:
			w.WriteHeader(http.StatusNoContent)
		case "null":
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Error("missing or invalid route payload")
		}
	}))
	defer server.Close()
	gw, err := newKong(GatewayOptions{AdminUrl: server.URL, QuotaAPIURL: server.URL, ServiceToken: "token"})
	require.NoError(t, err)
	k := gw.(*Kong)
	require.NoError(t, k.setRouteConfig("model", &state.Route{ModelProtocols: map[string][]string{"alias": {"anthropic.messages"}}}))
	require.ErrorIs(t, k.setRouteConfig("model", nil), ErrConfigPersist)
}
