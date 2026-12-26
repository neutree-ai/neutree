package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/cmd/neutree-api/app/config"
	"github.com/neutree-ai/neutree/internal/middleware"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestGrafanaProxyAndAuthenticatedMetadata(t *testing.T) {
	const secret = "test-secret"
	store := storagemocks.NewMockStorage(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	router := gin.New()
	_, err := NewBuilder().WithConfig(&config.APIConfig{
		GinEngine:    router,
		AuthConfig:   middleware.AuthConfig{JwtSecret: secret},
		Storage:      store,
		StaticConfig: &config.StaticConfig{Dir: t.TempDir()},
		AuthEndpoint: "http://auth:9999",
		GrafanaURL:   upstream.URL,
	}).Build()
	require.NoError(t, err)
	for path, want := range map[string]int{
		"/api/v1/grafana/d/overview":        http.StatusNoContent,
		"/api/v1/system/info":               http.StatusUnauthorized,
		"/api/v1/accelerators/capabilities": http.StatusUnauthorized,
	} {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		assert.Equal(t, want, res.Code, path)
	}

	claims := middleware.Claims{UserID: uuid.NewString(), SessionID: uuid.NewString()}
	store.EXPECT().IsSessionActive(claims.SessionID, claims.UserID).Return(true, nil)
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/system/info", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req)
	require.Equal(t, http.StatusOK, res.Code)
	var info map[string]any
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &info))
	assert.Equal(t, "/api/v1/grafana", info["grafana_url"])

	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/accelerators/capabilities", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	res = httptest.NewRecorder()
	router.ServeHTTP(res, req)
	require.Equal(t, http.StatusOK, res.Code)
	var capabilities map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &capabilities))
	assert.JSONEq(t, `{
		"device_cordon":{"cluster_types":["kubernetes"],"min_cluster_version":"1.3.1-0","requires_virtualization":true},
		"device_placement":{"cluster_types":["kubernetes"],"min_cluster_version":"v1.1.0-0","requires_virtualization":true}
	}`, string(capabilities["nvidia_gpu"]))
	assert.JSONEq(t, `{}`, string(capabilities["amd_gpu"]))
}

func TestNewBuilder(t *testing.T) {
	builder := NewBuilder()
	if builder == nil {
		t.Fatal("Expected NewBuilder to return a non-nil Builder")
	}

	if len(builder.routeInits) == 0 {
		t.Error("Expected NewBuilder to register default routeInits")
	}
	if len(builder.middlewareInits) == 0 {
		t.Error("Expected NewBuilder to register default middlewareInits")
	}
	if len(builder.routesToMiddlewares) == 0 {
		t.Error("Expected NewBuilder to register default routesToMiddlewares")
	}

	for _, name := range []string{"rest/static-node-clusters", "rest/static-nodes"} {
		if _, exists := builder.routeInits[name]; !exists {
			t.Errorf("Expected NewBuilder to register read-only %q route", name)
		}
		if _, exists := builder.routesToMiddlewares[name]; !exists {
			t.Errorf("Expected NewBuilder to register middleware for read-only %q route", name)
		}
	}
}

func TestBuilderWithConfig(t *testing.T) {
	builder := NewBuilder()
	config := &config.APIConfig{}
	builder.WithConfig(config)

	if builder.config != config {
		t.Errorf("Expected config to be set in builder, got %v", builder.config)
	}
}

func TestBuilderWithRoute(t *testing.T) {
	builder := NewBuilder()
	routeFactory := func(opts *RouteOptions) error {
		return nil
	}
	builder.WithRoute("test-route", routeFactory)

	if _, exists := builder.routeInits["test-route"]; !exists {
		t.Error("Expected route 'test-route' to be registered in builder")
	}
}

func TestBuilderWithGlobalMiddleware(t *testing.T) {
	builder := NewBuilder()
	middlewareFactory := func(opts *MiddlewareOptions) gin.HandlerFunc {
		return func(c *gin.Context) {}
	}

	builder.WithGlobalMiddleware(middlewareFactory)

	if len(builder.globalMiddlewaresInits) == 0 {
		t.Error("Expected global middlewares to be registered in builder")
	}
}

func TestBuilderWithMiddleware(t *testing.T) {
	builder := NewBuilder()
	middlewareFactory := func(opts *MiddlewareOptions) gin.HandlerFunc {
		return func(c *gin.Context) {}
	}

	builder.WithMiddleware("test-middleware", middlewareFactory, []string{"test-route"})

	if _, exists := builder.middlewareInits["test-middleware"]; !exists {
		t.Error("Expected middleware 'test-middleware' to be registered in builder")
	}
	if len(builder.routesToMiddlewares["test-route"]) == 0 {
		t.Error("Expected 'test-route' to have registered middlewares")
	}
	if builder.routesToMiddlewares["test-route"][0] != "test-middleware" {
		t.Errorf("Expected 'test-route' to have 'test-middleware', got %v", builder.routesToMiddlewares["test-route"])
	}

	builder.WithMiddleware("test-middleware", middlewareFactory, []string{"test-route-1"})

	if _, exists := builder.routesToMiddlewares["test-route-1"]; !exists {
		t.Error("Expected 'test-route-1' to have registered middlewares")
	}
	if len(builder.routesToMiddlewares["test-route-1"]) == 0 {
		t.Error("Expected 'test-route-1' to have registered middlewares")
	}
	if builder.routesToMiddlewares["test-route-1"][0] != "test-middleware" {
		t.Errorf("Expected 'test-route-1' to have 'test-middleware', got %v", builder.routesToMiddlewares["test-route-1"])
	}

	builder.WithMiddleware("test-middleware", middlewareFactory, []string{"test-route-1"})
	if len(builder.routesToMiddlewares["test-route-1"]) != 1 {
		t.Error("Expected 'test-route-1' to have only one middleware registered")
	}
}
