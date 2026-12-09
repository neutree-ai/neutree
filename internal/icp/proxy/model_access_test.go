package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectCredentialsAndACL(t *testing.T) {
	app := appFor(t, Front, "")
	directTestKey(t, app)
	records := make(recordSink, 1)
	app.Sink = records
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"Authorization", "X-Api-Key", "Kong_Apikey"} {
			assert.Empty(t, r.Header.Get(h))
		}
		assert.Equal(t, "keep=yes", r.URL.RawQuery)
		fmt.Fprint(w, wireReply)
	}))
	defer backend.Close()
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(iePath, state.Route{Workspace: "ws", EndpointType: "internal", EndpointName: "ep", TargetURL: backend.URL})))
	base := *app.Store.Config().LookupAPIKey("client")
	for _, tc := range []struct {
		name, header, value, query, path string
		change                           func(*state.APIKey)
		status                           int
		code                             string
	}{
		{name: "bearer", header: "Authorization", value: "Bearer client", status: 200},
		{name: "anthropic key", header: "x-api-key", value: "client", status: 200},
		{name: "kong header", header: "kong_apikey", value: "client", status: 200},
		{name: "kong query", query: "&kong_apikey=client", status: 200},
		{name: "missing", status: 401}, {name: "unknown", header: "x-api-key", value: "wrong", status: 401},
		{name: "workspace", header: "x-api-key", value: "client", path: "/workspace/other/endpoint/ep" + chatSuffix, status: 403},
		{name: "no invoke", header: "x-api-key", value: "client", change: func(k *state.APIKey) { k.CanInvoke = false }, status: 403},
		{name: "removed route", header: "x-api-key", value: "client", path: eePath + chatSuffix, status: 404},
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
			req := post(path+"?keep=yes"+tc.query, `{"model":"m"}`)
			if tc.name == "no model" || tc.name == "denylist ignores model-less" {
				req.Method = http.MethodGet
			}
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			w := httptest.NewRecorder()
			app.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), tc.code)
			rec := <-records
			id := ""
			if tc.status != 401 {
				id = key.ID
			}
			require.Equal(t, id, rec["consumer"].(Record)["custom_id"])
			raw, err := json.Marshal(rec)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "kong_apikey")
		})
	}
}

func TestDirectVisibleModels(t *testing.T) {
	app := appFor(t, Front, "")
	directTestKey(t, app)
	const page = `{"object":"list","data":[{"id":"a"},{"id":"b","rank":9007199254740993},{"id":"c"}]}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Range"))
		assert.Empty(t, r.Header.Get("If-None-Match"))
		w.Header().Set("Content-Length", strconv.Itoa(len(page)))
		fmt.Fprint(w, page)
	}))
	defer up.Close()
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(iePath, state.Route{EndpointType: "internal", EndpointName: "ep", TargetURL: up.URL})))
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(eePath, state.Route{EndpointType: "external", EndpointName: "ee", ModelRoutes: []state.ModelRoute{{Model: "a"}, {Model: "b"}, {Model: "c"}}})))
	key := *app.Store.Config().LookupAPIKey("client")
	for _, path := range []string{eePath, iePath} {
		for _, suffix := range []string{modelsPath, "/anthropic/v1/models/"} {
			for _, mode := range []string{"some", "none", "disabled"} {
				key.AllowedModels = []state.AllowedModel{{Model: "a"}, {Model: "b"}}
				key.DeniedModels = []string{"a"}
				key.Disabled = mode == "disabled"
				if mode == "none" {
					key.AllowedModels = []state.AllowedModel{}
				}
				require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(key.ID, key)))
				w := httptest.NewRecorder()
				req := httptest.NewRequest("GET", path+suffix, nil)
				req.Header.Set("x-api-key", "client")
				req.Header.Set("Range", "bytes=0-128")
				req.Header.Set("If-None-Match", `"old-list"`)
				app.ServeHTTP(w, req)
				if key.Disabled {
					require.Equal(t, 403, w.Code)
					require.Contains(t, w.Body.String(), "key_disabled")
					continue
				}
				require.Equal(t, 200, w.Code)
				require.Empty(t, w.Header().Get("Content-Length"))
				var result struct {
					Data []struct {
						ID   string
						Rank int64
					}
					First string `json:"first_id"`
					Last  string `json:"last_id"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
				require.NotNil(t, result.Data)
				if mode == "none" {
					require.Empty(t, result.Data)
					require.Empty(t, result.First)
					require.Empty(t, result.Last)
					continue
				}
				require.Len(t, result.Data, 1)
				require.Equal(t, "b", result.Data[0].ID)
				if path == iePath {
					require.EqualValues(t, 9007199254740993, result.Data[0].Rank)
				}
				if suffix != modelsPath {
					require.Equal(t, "b", result.First)
					require.Equal(t, "b", result.Last)
				}
			}
		}
	}
}
