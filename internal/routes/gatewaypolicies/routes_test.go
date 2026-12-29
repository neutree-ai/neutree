package gatewaypolicies

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	routeQuery = "scope_type=route&workspace=prod&target_kind=external-endpoint&target_name=chat"
	routeBody  = `{"scope_type":"route","workspace":"prod","target_kind":"external-endpoint","target_name":"chat","chain":{"request":[{"id":"review","url":"http://review","credential":"secret"}]}}`
)

func api(t *testing.T, upstream http.HandlerFunc) func(string, string, string, bool) *httptest.ResponseRecorder {
	t.Helper()
	db := httptest.NewServer(upstream)
	t.Cleanup(db.Close)
	store, err := storage.New(storage.Options{AccessURL: db.URL, Scheme: "api", JwtSecret: "test-secret"})
	require.NoError(t, err)
	projectionStore, err := storage.New(storage.Options{AccessURL: db.URL, Scheme: "neutree_gateway", JwtSecret: "test-secret"})
	require.NoError(t, err)
	router := gin.New()
	Register(router.Group("/api/v1"), []gin.HandlerFunc{func(c *gin.Context) {
		c.Set("user_id", "caller")
		if c.GetHeader("Authorization") == "sk_test" {
			c.Set("postgrest_token", "key-jwt")
		}
	}}, store, projectionStore, db.URL, "http://neutree-callout:8090")
	return func(method, path, body string, key bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/gateway_policies"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer user-jwt")
		if key {
			req.Header.Set("Authorization", "sk_test")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
}

func TestInvalidPolicy(t *testing.T) {
	call := api(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gateway_policies" {
			fmt.Fprint(w, "[]")
			return
		}
		assert.Equal(t, "/rpc/has_permission", r.URL.Path)
		fmt.Fprint(w, "true")
	})
	for _, tc := range []struct{ method, path, body string }{
		{"DELETE", "?workspace=prod", ""},
		{"DELETE", "?scope_type=global&workspace=prod", ""},
		{"DELETE", "?scope_type=workspace&target_name=chat&workspace=prod", ""},
		{"DELETE", "?scope_type=route&workspace=prod&target_name=chat", ""},
		{"GET", "/effective?workspace=_all_&kind=endpoint&name=x", ""},
		{"GET", "/effective?workspace=prod&kind=external_endpoint&name=x", ""},
		{"GET", "?kind=endpoint", ""},
		{"GET", "?target_kind=external_endpoint", ""},
		{"DELETE", "?scope_type=global&unknown=value", ""},
		{"GET", "/effective?workspace=prod&kind=endpoint&name=x&unknown=value", ""},
		{"PUT", "", `{"scope_type":"workspace","workspace":"_all_"}`},
		{"PUT", "", `{"scope_type":"global"}`},
		{"PUT", "", `{"scope_type":"global","chain":{"request":[]}}`},
		{"PUT", "", `{"scope_type":"global","chain":{"request":[{"id":"bad","url":"file:///x"}]}}`},
	} {
		assert.Equal(t, 400, call(tc.method, tc.path, tc.body, false).Code, "%+v", tc)
	}
}

func TestBrokenStoredPolicyCanBeReadAndRepaired(t *testing.T) {
	call := api(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rpc/has_permission":
			fmt.Fprint(w, "true")
		case "/gateway_policies":
			fmt.Fprint(w, `[{"id":42,"scope_type":"global","chain":{"request":[{"id":"keep","url":"http://keep","credential":"secret","unknown_field":true}]}}]`)
		case "/rpc/upsert_gateway_policy":
			var params struct {
				Chain map[string][]map[string]any `json:"p_chain"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&params))
			assert.Equal(t, "secret", params.Chain["request"][0]["credential"])
			fmt.Fprint(w, `{"id":42,"scope_type":"global","chain":{"request":[{"id":"fixed","url":"http://policy","fail_mode":"close"}]}}`)
		default:
			http.NotFound(w, r)
		}
	})

	list := call("GET", "", "", false)
	require.Equal(t, 200, list.Code)
	assert.JSONEq(t, `[]`, list.Body.String())

	put := call("PUT", "", `{"scope_type":"global","chain":{"request":[{"id":"keep","url":"http://keep"}]}}`, false)
	require.Equal(t, 200, put.Code, put.Body.String())
	assert.Contains(t, put.Body.String(), `"id":"fixed"`)
}

func TestListCallerScope(t *testing.T) {
	var prodChecks atomic.Int32
	call := api(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway_policies":
			assert.Equal(t, "eq.prod", r.URL.Query().Get("workspace"))
			fmt.Fprint(w, `[{"scope_type":"workspace","workspace":"prod"},`+routeBody+`]`)
		case "/rpc/has_permission":
			assert.Equal(t, "Bearer key-jwt", r.Header.Get("Authorization"))
			var p map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&p))
			assert.Equal(t, "caller", p["user_uuid"])
			assert.Equal(t, "gateway_policy:read", p["required_permission"])
			assert.Equal(t, "prod", p["workspace"])
			prodChecks.Add(1)
			fmt.Fprint(w, "true")
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	})
	w := call("GET", "?workspace=prod", "", true)
	require.Equal(t, 200, w.Code)
	assert.Contains(t, w.Body.String(), "chat")
	assert.Contains(t, w.Body.String(), `"has_credential":true`)
	assert.NotContains(t, w.Body.String(), `"credential"`)
	assert.NotContains(t, w.Body.String(), "secret")
	assert.EqualValues(t, 1, prodChecks.Load())
	assert.Equal(t, 403, call("DELETE", "?scope_type=global", "", true).Code)
}

func TestListOnlyGrantedScopes(t *testing.T) {
	call := api(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gateway_policies" {
			fmt.Fprint(w, `[{"scope_type":"global","chain":{"request":[{"id":"global","url":"http://policy"}]}},{"scope_type":"workspace","workspace":"prod","chain":{"request":[{"id":"prod","url":"http://policy"}]}},{"scope_type":"workspace","workspace":"hidden","chain":{"request":[{"id":"hidden","url":"http://policy"}]}}]`)
			return
		}
		var p map[string]any
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&p))
		assert.Contains(t, p, "workspace")
		fmt.Fprint(w, p["workspace"] == "prod" || p["workspace"] == nil)
	})
	for _, key := range []bool{true, false} {
		w := call("GET", "", "", key)
		require.Equal(t, 200, w.Code)
		assert.Equal(t, !key, strings.Contains(w.Body.String(), "global"))
		assert.Contains(t, w.Body.String(), "prod")
		assert.NotContains(t, w.Body.String(), "hidden")
	}
}

func TestRouteMutation(t *testing.T) {
	var deletes atomic.Int32
	call := api(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rpc/has_permission":
			assert.Equal(t, "Bearer user-jwt", r.Header.Get("Authorization"))
			var p map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&p))
			assert.Equal(t, "gateway_policy:write", p["required_permission"])
			assert.Equal(t, "prod", p["workspace"])
			fmt.Fprint(w, "true")
		case "/gateway_policies":
			assert.Equal(t, "eq.external-endpoint", r.URL.Query().Get("target_kind"))
			assert.Equal(t, "eq.chat", r.URL.Query().Get("target_name"))
			fmt.Fprint(w, "[]")
		case "/workspaces", "/external_endpoints":
			q := r.URL.Query()
			assert.Equal(t, "is.null", q.Get("metadata->>deletion_timestamp"))
			if r.URL.Path == "/workspaces" {
				assert.Equal(t, "eq.prod", q.Get("metadata->>name"))
			} else {
				assert.Equal(t, "eq.chat", q.Get("metadata->>name"))
				assert.Equal(t, "eq.prod", q.Get("metadata->>workspace"))
			}
			fmt.Fprint(w, `[{"count":1}]`)
		case "/rpc/upsert_gateway_policy", "/rpc/delete_gateway_policy":
			assert.NotEqual(t, "Bearer user-jwt", r.Header.Get("Authorization"))
			var p map[string]any
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&p))
			assert.Equal(t, "route:/workspace/prod/external-endpoint/chat", p["p_scope_key"])
			if r.URL.Path == "/rpc/upsert_gateway_policy" {
				assert.Contains(t, fmt.Sprint(p["p_chain"]), "secret")
				fmt.Fprint(w, routeBody)
			} else if deletes.Add(1) == 1 {
				w.WriteHeader(500)
				fmt.Fprint(w, `{"message":"delete failed"}`)
			} else {
				w.WriteHeader(204)
			}
		default:
			t.Errorf("unexpected %s", r.URL)
		}
	})
	w := call("PUT", "", routeBody, false)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"has_credential":true`)
	assert.NotContains(t, w.Body.String(), `"credential"`)
	assert.NotContains(t, w.Body.String(), "secret")
	for _, status := range []int{500, 204, 204} {
		assert.Equal(t, status, call("DELETE", "?"+routeQuery, "", false).Code)
	}
}

func TestCredentialEdits(t *testing.T) {
	const stored = `{"scope_type":"global","chain":{
		"ingress":[{"id":"p","url":"http://review","credential":"ingress-key"}],
		"request":[{"id":"remove","url":"http://review","credential":"removed-key"},
		           {"id":"p","url":"http://review","credential":"request-key"}]}}`
	for _, tc := range []struct {
		name, url, fields, want string
	}{
		{"preserve by stage and ID", "http://review", `,"credential":""`, "request-key"},
		{"new URL", "http://other", "", ""},
		{"clear", "http://review", `,"clear_credential":true`, ""},
		{"rotate", "http://review", `,"credential":"replacement"`, "replacement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := api(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/rpc/has_permission":
					fmt.Fprint(w, "true")
				case "/gateway_policies":
					assert.Equal(t, "eq.global", r.URL.Query().Get("scope_type"))
					fmt.Fprint(w, "["+stored+"]")
				case "/rpc/upsert_gateway_policy":
					var params struct {
						Chain map[string][]map[string]any `json:"p_chain"`
					}
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&params))
					expected := map[string]any{"id": "p", "url": tc.url, "fail_mode": "close"}
					if tc.want != "" {
						expected["credential"] = tc.want
					}
					assert.Equal(t, []map[string]any{expected}, params.Chain["request"])
					assert.Equal(t, "ingress-key", params.Chain["ingress"][0]["credential"])
					json.NewEncoder(w).Encode(map[string]any{"scope_type": "global", "chain": params.Chain})
				default:
					t.Errorf("unexpected %s", r.URL)
				}
			})
			body := fmt.Sprintf(`{"scope_type":"global","chain":{"ingress":[{"id":"p","url":"http://review"}],"request":[{"id":"p","url":"%s"%s}]}}`, tc.url, tc.fields)
			w := call("PUT", "", body, false)
			require.Equal(t, 200, w.Code)
			assert.NotContains(t, w.Body.String(), `"credential"`)
			assert.NotContains(t, w.Body.String(), "clear_credential")
			var result struct {
				Chain apiChain[outputItem] `json:"chain"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			assert.True(t, result.Chain.Ingress[0].HasCredential)
			assert.Equal(t, tc.want != "", result.Chain.Request[0].HasCredential)
		})
	}
}

func TestCredentialErrors(t *testing.T) {
	for _, clear := range []bool{true, false} {
		call := api(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/rpc/has_permission":
				fmt.Fprint(w, "true")
			case "/gateway_policies":
				assert.False(t, clear)
				fmt.Fprint(w, "[]")
			default:
				t.Errorf("unexpected %s", r.URL)
			}
		})
		value := "private-value"
		if !clear {
			value += "\\n"
		}
		body := fmt.Sprintf(`{"scope_type":"global","chain":{"request":[{"id":"p","url":"http://review","credential":"%s","clear_credential":%t}]}}`, value, clear)
		w := call("PUT", "", body, false)
		require.Equal(t, 400, w.Code)
		assert.Contains(t, w.Body.String(), "GATEWAY_POLICY_INVALID_CHAIN")
		assert.NotContains(t, w.Body.String(), "private-value")
	}
}

func TestMissingOrForbiddenTarget(t *testing.T) {
	for _, tc := range []struct {
		method, path, missing string
		status                int
	}{
		{"PUT", "", "denied", 403}, {"PUT", "", "/workspaces", 404}, {"PUT", "", "/external_endpoints", 404},
		{"GET", "/effective?workspace=prod&kind=endpoint&name=chat", "/endpoints", 404},
	} {
		call := api(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/rpc/has_permission":
				fmt.Fprint(w, tc.missing != "denied")
			case "/gateway_policies":
				assert.NotEqual(t, "denied", tc.missing)
				fmt.Fprint(w, "[]")
			case tc.missing:
				fmt.Fprint(w, `[{"count":0}]`)
			case "/workspaces":
				fmt.Fprint(w, `[{"count":1}]`)
			default:
				t.Errorf("unexpected %s", r.URL)
			}
		})
		assert.Equal(t, tc.status, call(tc.method, tc.path, routeBody, false).Code)
	}
}

func TestEffectivePolicy(t *testing.T) {
	for kind, perm := range map[string]string{"endpoint": "endpoint:read", "external-endpoint": "external_endpoint:read"} {
		call := api(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/rpc/has_permission":
				var p map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&p))
				assert.Equal(t, perm, p["required_permission"])
				assert.Equal(t, "prod", p["workspace"])
				fmt.Fprint(w, "true")
			case "/endpoints", "/external_endpoints":
				fmt.Fprint(w, `[{"count":1}]`)
			case "/config_entries":
				assert.Equal(t, "neutree_gateway", r.Header.Get("Accept-Profile"))
				assert.Equal(t, "eq.policy", r.URL.Query().Get("resource"))
				assert.Contains(t, r.URL.Query().Get("key"), "global")
				fmt.Fprint(w, `[{"key":"global","payload":{"request":[{"id":"global","url":"http://global"}]}},{"key":"workspace:prod","payload":{"request":[{"id":"workspace","url":"http://workspace"}]}},{"key":"route:/workspace/prod/`+kind+`/chat","payload":{"request":[{"id":"route","url":"http://route"}]}}]`)
			default:
				t.Errorf("unexpected %s", r.URL)
			}
		})
		w := call("GET", "/effective?workspace=prod&kind="+kind+"&name=chat", "", false)
		require.Equal(t, 200, w.Code)
		assert.JSONEq(t, `{"stages":{"ingress":[],"request":[{"scope":"global","count":1},{"scope":"workspace","count":1},{"scope":"route","count":1}],"response":[],"response_stream":[]}}`, w.Body.String())
	}
}

func TestReconcileSkipsIncompatiblePolicies(t *testing.T) {
	var applied atomic.Int32
	db := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway_policies":
			fmt.Fprintf(w, `[
				{"scope_type":"global","chain":{"request":[{"unknown_field":true}]}},
				{"scope_type":"workspace","workspace":"prod","chain":{"request":[{"id":"bad","url":"invalid"}]}},
				%s
			]`, routeBody)
		case "/rpc/reconcile_gateway_policy":
			var params struct {
				Key      string                     `json:"p_scope_key"`
				Expected map[string]json.RawMessage `json:"p_expected_chain"`
			}
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&params))
			assert.Equal(t, "route:/workspace/prod/external-endpoint/chat", params.Key)
			assert.Len(t, params.Expected, 1, "omitted stages must stay absent for the SQL equality check")
			applied.Add(1)
			fmt.Fprint(w, "true")
		default:
			http.NotFound(w, r)
		}
	}))
	defer db.Close()

	store, err := storage.New(storage.Options{AccessURL: db.URL, Scheme: "api", JwtSecret: "test-secret"})
	require.NoError(t, err)
	require.NoError(t, Reconcile(store, "http://neutree-callout:8090"))
	require.Equal(t, int32(1), applied.Load())
}

func TestReconcileBuiltinIntentWithoutURL(t *testing.T) {
	var applied atomic.Bool
	db := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway_policies":
			fmt.Fprint(w, `[{"scope_type":"global","chain":{"request":[{"id":"prompt","builtin":"system_prompt","config":{"prefix":"policy"}}]}}]`)
		case "/rpc/reconcile_gateway_policy":
			var params struct {
				Compiled state.PolicyChain `json:"p_compiled_chain"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&params))
			require.Equal(t, "http://neutree-callout:8090/v1/system-prompt", params.Compiled.Request[0].URL)
			applied.Store(true)
			fmt.Fprint(w, "true")
		default:
			http.NotFound(w, r)
		}
	}))
	defer db.Close()

	store, err := storage.New(storage.Options{AccessURL: db.URL, Scheme: "api", JwtSecret: "test-secret"})
	require.NoError(t, err)
	require.NoError(t, Reconcile(store, "http://neutree-callout:8090"))
	require.True(t, applied.Load())
}
