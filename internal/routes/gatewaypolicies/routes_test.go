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

	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	routeQuery = "scope_type=route&workspace=prod&target_kind=external-endpoint&target_name=chat"
	routeBody  = `{"scope_type":"route","workspace":"prod","target_kind":"external-endpoint","target_name":"chat","chain":{"request":[{"id":"review","url":"http://review","credential_ref":"token"}]}}`
)

func api(t *testing.T, upstream http.HandlerFunc) func(string, string, string, bool) *httptest.ResponseRecorder {
	t.Helper()
	db := httptest.NewServer(upstream)
	t.Cleanup(db.Close)
	store, err := storage.New(storage.Options{AccessURL: db.URL, Scheme: "api", JwtSecret: "test-secret"})
	require.NoError(t, err)
	router := gin.New()
	Register(router.Group("/api/v1"), []gin.HandlerFunc{func(c *gin.Context) {
		c.Set("user_id", "caller")
		if c.GetHeader("Authorization") == "sk_test" {
			c.Set("postgrest_token", "key-jwt")
		}
	}}, store, db.URL)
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
		{"PUT", "", `{"scope_type":"workspace","workspace":"_all_"}`},
		{"PUT", "", `{"scope_type":"global"}`},
		{"PUT", "", `{"scope_type":"global","chain":{"request":[]}}`},
		{"PUT", "", `{"scope_type":"global","chain":{"request":[{"id":"bad","url":"file:///x"}]}}`},
	} {
		assert.Equal(t, 400, call(tc.method, tc.path, tc.body, false).Code, "%+v", tc)
	}
}

func TestListCallerScope(t *testing.T) {
	var prodChecks atomic.Int32
	call := api(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/gateway_policies":
			assert.Equal(t, "eq.prod", r.URL.Query().Get("workspace"))
			fmt.Fprint(w, `[{"scope_type":"workspace","workspace":"prod"},{"scope_type":"route","workspace":"prod","target_name":"chat"}]`)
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
	assert.EqualValues(t, 1, prodChecks.Load())
	assert.Equal(t, 403, call("DELETE", "?scope_type=global", "", true).Code)
}

func TestListOnlyGrantedScopes(t *testing.T) {
	call := api(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gateway_policies" {
			fmt.Fprint(w, `[{"scope_type":"global"},{"scope_type":"workspace","workspace":"prod"},{"scope_type":"workspace","workspace":"hidden"}]`)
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
				assert.NotNil(t, p["p_chain"])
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
	for i := 0; i < 2; i++ {
		w := call("PUT", "", routeBody, false)
		require.Equal(t, 200, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "review")
	}
	for _, status := range []int{500, 204, 204} {
		assert.Equal(t, status, call("DELETE", "?"+routeQuery, "", false).Code)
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
			case "/gateway_policies":
				q := r.URL.Query()
				if q.Get("scope_type") == "eq.route" {
					assert.Equal(t, "eq."+kind, q.Get("target_kind"))
					assert.Equal(t, "eq.chat", q.Get("target_name"))
				}
				fmt.Fprint(w, "["+routeBody+"]")
			default:
				t.Errorf("unexpected %s", r.URL)
			}
		})
		w := call("GET", "/effective?workspace=prod&kind="+kind+"&name=chat", "", false)
		require.Equal(t, 200, w.Code)
		assert.JSONEq(t, `{"stages":{"ingress":[],"request":[{"scope":"global","count":1},{"scope":"workspace","count":1},{"scope":"route","count":1}],"response":[],"response_stream":[]}}`, w.Body.String())
	}
}
