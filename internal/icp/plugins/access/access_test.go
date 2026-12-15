package access

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type auditSink struct{ record proxy.Record }

func (s *auditSink) Enqueue(record proxy.Record) bool { s.record = record; return true }
func (*auditSink) Drain(context.Context) error        { return nil }

func TestDirectCredentialsAndACL(t *testing.T) {
	const (
		iePath     = "/workspace/ws/endpoint/ep"
		eePath     = "/workspace/ws/external-endpoint/ee"
		chatSuffix = "/v1/chat/completions"
		modelsPath = "/v1/models"
	)
	opts, err := proxy.ParseOptions([]string{"--backend-mode=direct"})
	require.NoError(t, err)
	app := proxy.NewServer(opts, &state.Store{}, state.NewRuntime(1))
	require.NoError(t, app.Store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{})))
	audit := &auditSink{}
	app.Sink = audit
	app.Plugins = []proxy.Plugin{Factory(), func(rc *proxy.RequestContext) any {
		for _, h := range []string{"Authorization", "X-Api-Key", "Kong_Apikey", "Kong-Apikey"} {
			assert.Empty(t, rc.Request.Header.Get(h))
		}
		assert.Equal(t, "keep=yes", rc.Request.URL.RawQuery)
		assert.NotContains(t, rc.Request.RequestURI, "kong_apikey")
		return nil
	}, FinalModel()}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"Authorization", "X-Api-Key", "Kong_Apikey", "Kong-Apikey"} {
			assert.Empty(t, r.Header.Get(h))
		}
		assert.Equal(t, "keep=yes", r.URL.RawQuery)
		fmt.Fprint(w, `{"choices":[]}`)
	}))
	defer backend.Close()
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(iePath, state.Route{Workspace: "ws", EndpointType: "internal", EndpointName: "ep", TargetURL: backend.URL})))
	base := state.APIKey{ID: "test-key", Workspace: "ws", SecretHash: state.HashSecret("client"), CanInvoke: true}
	for _, tc := range []struct {
		name, header, value, query, path string
		change                           func(*state.APIKey)
		status                           int
		code                             string
	}{
		{name: "bearer", header: "Authorization", value: "Bearer client", query: "&kong_apikey=other", status: 200},
		{name: "anthropic key", header: "x-api-key", value: "client", query: "&kong_apikey=other", status: 200},
		{name: "kong header", header: "kong_apikey", value: "client", query: "&kong_apikey=other", status: 200},
		{name: "kong hyphen", header: "Kong-Apikey", value: "client", query: "&kong_apikey=other", status: 200},
		{name: "kong query", query: "&kong_apikey=client", status: 200},
		{name: "missing", status: 401}, {name: "unknown", header: "x-api-key", value: "wrong", status: 401},
		{name: "workspace", header: "x-api-key", value: "client", path: "/workspace/other/endpoint/ep" + chatSuffix, status: 403},
		{name: "no invoke", header: "x-api-key", value: "client", change: func(k *state.APIKey) { k.CanInvoke = false }, status: 403},
		{name: "removed route", header: "x-api-key", value: "client", path: eePath + chatSuffix, status: 404},
		{name: "missing route prefix", header: "x-api-key", value: "client", path: modelsPath, status: 404},
		{name: "disabled", header: "x-api-key", value: "client", change: func(k *state.APIKey) { k.Disabled = true }, status: 403, code: "key_disabled"},
		{name: "scope match", header: "x-api-key", value: "client", change: func(k *state.APIKey) {
			k.AllowedModels = []state.AllowedModel{{Model: "m", Type: "internal", EndpointName: "ep"}}
		}, status: 200},
		{name: "wrong type", header: "x-api-key", value: "client", change: func(k *state.APIKey) { k.AllowedModels = []state.AllowedModel{{Model: "m", Type: "external"}} }, status: 403, code: "model_not_permitted"},
		{name: "wrong endpoint", header: "x-api-key", value: "client", change: func(k *state.APIKey) { k.AllowedModels = []state.AllowedModel{{Model: "m", EndpointName: "elsewhere"}} }, status: 403, code: "model_not_permitted"},
		{name: "explicit empty", header: "x-api-key", value: "client", change: func(k *state.APIKey) { k.AllowedModels = []state.AllowedModel{} }, status: 403, code: "model_not_permitted"},
		{name: "denied overrides allowed", header: "x-api-key", value: "client", change: func(k *state.APIKey) {
			k.AllowedModels = []state.AllowedModel{{Model: "m"}}
			k.DeniedModels = []string{"m"}
		}, status: 403, code: "model_not_permitted"},
		{name: "no model", header: "x-api-key", value: "client", path: iePath + modelsPath + "/m", change: func(k *state.APIKey) { k.AllowedModels = []state.AllowedModel{{Model: "m"}} }, status: 403, code: "model_not_permitted"},
		{name: "denylist ignores model-less", header: "x-api-key", value: "client", path: iePath + modelsPath + "/m", change: func(k *state.APIKey) { k.DeniedModels = []string{"m"} }, status: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := base
			if tc.change != nil {
				tc.change(&key)
			}
			require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(key.ID, key)))
			path := tc.path
			if path == "" {
				path = iePath + chatSuffix
			}
			url := path + "?keep=yes" + tc.query
			var req *http.Request
			if strings.HasSuffix(path, chatSuffix) {
				req = httptest.NewRequest(http.MethodPost, url, strings.NewReader(`{"model":"m"}`))
				req.Header.Set("Content-Type", "application/json")
			} else {
				req = httptest.NewRequest(http.MethodGet, url, nil)
			}
			// A lower-priority credential must never override the selected key.
			switch tc.header {
			case "x-api-key":
				req.Header.Set("Authorization", "Bearer other")
			case "Authorization":
				req.Header.Set("Kong_Apikey", "other")
			case "kong_apikey":
				req.Header.Set("Kong-Apikey", "other")
			}
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			audit.record = nil
			w := httptest.NewRecorder()
			app.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.code != "" {
				require.Contains(t, w.Body.String(), tc.code)
			}
			rec := audit.record
			require.NotNil(t, rec)
			id := ""
			if tc.status != 401 {
				id = key.ID
			}
			require.Equal(t, id, rec["consumer"].(proxy.Record)["custom_id"])
			raw, err := json.Marshal(rec)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "kong_apikey")
		})
	}
}
