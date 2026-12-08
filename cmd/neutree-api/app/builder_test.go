package app

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/cmd/neutree-api/app/config"
	"github.com/neutree-ai/neutree/internal/middleware"
)

func TestGrafanaProxyDoesNotRequireNeutreeAuthentication(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	router := gin.New()
	_, err := NewBuilder().WithConfig(&config.APIConfig{
		GinEngine:    router,
		AuthConfig:   middleware.AuthConfig{JwtSecret: "test-secret"},
		StaticConfig: &config.StaticConfig{Dir: t.TempDir()},
		AuthEndpoint: "http://auth:9999",
		GrafanaURL:   upstream.URL,
	}).Build()
	require.NoError(t, err)
	server := httptest.NewServer(router)
	defer server.Close()
	for _, tc := range []struct {
		method string
		path   string
		status int
	}{
		{http.MethodGet, "/api/v1/grafana/d/overview", http.StatusNoContent},
		{http.MethodGet, "/api/v1/system/info", http.StatusUnauthorized},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, server.URL+tc.path, nil)
			require.NoError(t, err)
			res, err := server.Client().Do(req)
			require.NoError(t, err)
			defer res.Body.Close()
			assert.Equal(t, tc.status, res.StatusCode)
		})
	}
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
