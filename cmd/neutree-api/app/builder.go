package app

import (
	"fmt"

	"github.com/gin-contrib/static"
	"github.com/gin-gonic/gin"
	"k8s.io/klog"

	"github.com/neutree-ai/neutree/cmd/neutree-api/app/config"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/internal/routes/alerts"
	"github.com/neutree-ai/neutree/internal/routes/auth"
	"github.com/neutree-ai/neutree/internal/routes/benchmarks"
	"github.com/neutree-ai/neutree/internal/routes/billing"
	"github.com/neutree-ai/neutree/internal/routes/clusters"
	"github.com/neutree-ai/neutree/internal/routes/credentials"
	"github.com/neutree-ai/neutree/internal/routes/datasets"
	"github.com/neutree-ai/neutree/internal/routes/images"
	"github.com/neutree-ai/neutree/internal/routes/jobs"
	"github.com/neutree-ai/neutree/internal/routes/locales"
	"github.com/neutree-ai/neutree/internal/routes/logs"
	"github.com/neutree-ai/neutree/internal/routes/models"
	"github.com/neutree-ai/neutree/internal/routes/observations"
	"github.com/neutree-ai/neutree/internal/routes/proxies"
	"github.com/neutree-ai/neutree/internal/routes/system"
	publicaccelerator "github.com/neutree-ai/neutree/pkg/accelerator"
)

// Builder is the API application builder
type Builder struct {
	routeInits             map[string]RouteFactory
	middlewareInits        map[string]MiddlewareFactory
	routesToMiddlewares    map[string][]string
	config                 *config.APIConfig
	globalMiddlewaresInits []MiddlewareFactory
	acceleratorPlugins     []publicaccelerator.Plugin
}

// NewBuilder creates a new API builder
func NewBuilder() *Builder {
	b := &Builder{
		middlewareInits:        make(map[string]MiddlewareFactory),
		routeInits:             make(map[string]RouteFactory),
		routesToMiddlewares:    make(map[string][]string),
		globalMiddlewaresInits: []MiddlewareFactory{},
	}

	// Register default route handlers
	defaultRouteInits := map[string]RouteFactory{
		"models":           ModelsRouteFactory(models.RegisterModelsRoutes),
		"serve-proxy":      ProxiesRouteFactory(proxies.RegisterRayServeProxyRoutes),
		"dashboard-proxy":  ProxiesRouteFactory(proxies.RegisterRayDashboardProxyRoutes),
		"k8s-proxy":        ProxiesRouteFactory(proxies.RegisterKubernetesProxyRoutes),
		"endpoint-logs":    LogsRouteFactory(logs.RegisterEndpointLogsRoutes),
		"job-logs":         LogsRouteFactory(logs.RegisterJobLogsRoutes),
		"job-artifacts":    JobsRouteFactory(jobs.RegisterJobArtifactRoutes),
		"dataset-preview":  DatasetsRouteFactory(datasets.RegisterDatasetPreviewRoutes),
		"dataset-source":   LogsRouteFactory(logs.RegisterDatasetSourceRoutes),
		"benchmark-job":    BenchmarksRouteFactory(benchmarks.RegisterBenchmarkJobRoutes),
		"ai-traces":        LogsRouteFactory(logs.RegisterAITraceRoutes),
		"billing":          BillingRouteFactory(billing.RegisterBillingRoutes),
		"gateway-policies": registerGatewayPolicies,
		"system":           SystemRouteFactory(system.RegisterSystemRoutes),
		"locales": func(deps *RouteOptions) error {
			locales.RegisterLocaleRoutes(deps.Group, deps.Middlewares)
			return nil
		},
		"accelerator-observations": func(deps *RouteOptions) error {
			observations.RegisterRoutes(deps.Group, deps.Middlewares, &observations.Dependencies{
				ClusterCacheProviders:   deps.Config.ClusterCacheProviders,
				KVCacheProviders:        deps.Config.KVCacheProviders,
				Storage:                 deps.Config.Storage,
				MetricsURL:              deps.Config.MetricsURL,
				ExtraAcceleratorMetrics: deps.Config.ExtraAcceleratorMetrics,
				ExtraAcceleratorLabels:  deps.Config.ExtraAcceleratorLabels,
			})
			return nil
		},
		// Auth route (no auth required for authentication itself)
		"auth": AuthRouteFactory(auth.RegisterAuthRoutes),
		// Credentials route is used for get resource with sensitive data
		"credentials": CredentialsRouteFactory(credentials.RegisterCredentialsRoutes),
		// PostgREST proxy routes
		// Auth middleware is applied to:
		// - Validate and pass-through JWT tokens to PostgREST
		// - Convert API keys (sk_*) to PostgREST-compatible JWT tokens
		"rest/api-keys":                     ProxiesRouteFactory(proxies.RegisterAPIKeyRoutes),
		"rest/workspaces":                   ProxiesRouteFactory(proxies.RegisterWorkspaceRoutes),
		"rest/roles":                        ProxiesRouteFactory(proxies.RegisterRoleRoutes),
		"rest/role-assignments":             ProxiesRouteFactory(proxies.RegisterRoleAssignmentRoutes),
		"rest/user-profiles":                ProxiesRouteFactory(proxies.RegisterUserProfileRoutes),
		"rest/clusters":                     ProxiesRouteFactory(proxies.RegisterClusterRoutes),
		"clusters":                          ClustersRouteFactory(clusters.RegisterClusterRoutes),
		"images":                            ImagesRouteFactory(images.RegisterImageRoutes),
		"rest/static-node-clusters":         ProxiesRouteFactory(proxies.RegisterStaticNodeClusterRoutes),
		"rest/static-nodes":                 ProxiesRouteFactory(proxies.RegisterStaticNodeRoutes),
		"rest/image-registries":             ProxiesRouteFactory(proxies.RegisterImageRegistryRoutes),
		"rest/model-registries":             ProxiesRouteFactory(proxies.RegisterModelRegistryRoutes),
		"rest/endpoints":                    ProxiesRouteFactory(proxies.RegisterEndpointRoutes),
		"rest/engines":                      ProxiesRouteFactory(proxies.RegisterEngineRoutes),
		"rest/model-catalogs":               ProxiesRouteFactory(proxies.RegisterModelCatalogRoutes),
		"rest/oem-configs":                  ProxiesRouteFactory(proxies.RegisterOEMConfigRoutes),
		"rest/rpc":                          ProxiesRouteFactory(proxies.RegisterPostgrestRPCProxyRoutes),
		"rest/external-endpoints":           ProxiesRouteFactory(proxies.RegisterExternalEndpointRoutes),
		"rest/identity-sources":             ProxiesRouteFactory(proxies.RegisterIdentitySourceRoutes),
		"rest/log-sinks":                    ProxiesRouteFactory(proxies.RegisterLogSinkRoutes),
		"rest/jobs":                         ProxiesRouteFactory(proxies.RegisterJobRoutes),
		"rest/datasets":                     ProxiesRouteFactory(proxies.RegisterDatasetRoutes),
		"rest/benchmarks":                   ProxiesRouteFactory(proxies.RegisterBenchmarkRoutes),
		"rest/org-units":                    ProxiesRouteFactory(proxies.RegisterOrgUnitRoutes),
		"rest/org-unit-members":             ProxiesRouteFactory(proxies.RegisterOrgUnitMemberRoutes),
		"rest/teams":                        ProxiesRouteFactory(proxies.RegisterTeamRoutes),
		"rest/team-members":                 ProxiesRouteFactory(proxies.RegisterTeamMemberRoutes),
		"rest/group-policies":               ProxiesRouteFactory(proxies.RegisterGroupPolicyRoutes),
		"rest/service-accounts":             ProxiesRouteFactory(proxies.RegisterServiceAccountRoutes),
		"rest/team-application-permissions": ProxiesRouteFactory(proxies.RegisterTeamApplicationPermissionRoutes),
		"rest/alert-receivers":              ProxiesRouteFactory(proxies.RegisterAlertReceiverRoutes),
		"rest/alerts":                       ProxiesRouteFactory(proxies.RegisterAlertRoutes),
		"alert-rules":                       ProxiesRouteFactory(alerts.RegisterRuleRoutes),
	}

	for name, routeInit := range defaultRouteInits {
		b.routeInits[name] = routeInit
	}

	// Register default middleware handlers
	defaultMiddlewareInits := map[string]MiddlewareFactory{
		"auth": CommonMiddlewareFactory(middleware.Auth),
	}

	for name, middlewareInit := range defaultMiddlewareInits {
		b.middlewareInits[name] = middlewareInit
	}
	// Register default middlewares to routes
	defaultRoutesToMiddlewares := map[string][]string{
		"models":                   {"auth"},
		"serve-proxy":              {"auth"},
		"k8s-proxy":                {"auth"},
		"system":                   {"auth"},
		"locales":                  {"auth"},
		"endpoint-logs":            {"auth"},
		"job-logs":                 {"auth"},
		"job-artifacts":            {"auth"},
		"dataset-preview":          {"auth"},
		"accelerator-observations": {"auth"},
		"ai-traces":                {"auth"},
		"billing":                  {"auth"},
		"gateway-policies":         {"auth"},
		// PostgREST proxy routes now require auth middleware to:
		// 1. Validate JWT tokens (pass-through to PostgREST)
		// 2. Convert API keys to PostgREST-compatible JWT tokens
		"rest/api-keys":                     {"auth"},
		"rest/workspaces":                   {"auth"},
		"rest/roles":                        {"auth"},
		"rest/role-assignments":             {"auth"},
		"rest/user-profiles":                {"auth"},
		"rest/clusters":                     {"auth"},
		"clusters":                          {"auth"},
		"images":                            {"auth"},
		"rest/static-node-clusters":         {"auth"},
		"rest/static-nodes":                 {"auth"},
		"rest/image-registries":             {"auth"},
		"rest/model-registries":             {"auth"},
		"rest/endpoints":                    {"auth"},
		"rest/engines":                      {"auth"},
		"rest/model-catalogs":               {"auth"},
		"rest/oem-configs":                  {"auth"},
		"rest/rpc":                          {"auth"},
		"rest/external-endpoints":           {"auth"},
		"rest/identity-sources":             {"auth"},
		"rest/log-sinks":                    {"auth"},
		"rest/jobs":                         {"auth"},
		"rest/datasets":                     {"auth"},
		"rest/benchmarks":                   {"auth"},
		"rest/org-units":                    {"auth"},
		"rest/org-unit-members":             {"auth"},
		"rest/teams":                        {"auth"},
		"rest/team-members":                 {"auth"},
		"rest/group-policies":               {"auth"},
		"rest/service-accounts":             {"auth"},
		"rest/team-application-permissions": {"auth"},
		"rest/alert-receivers":              {"auth"},
		"rest/alerts":                       {"auth"},
		"alert-rules":                       {"auth"},
		"credentials":                       {"auth"},
	}

	for route, middlewares := range defaultRoutesToMiddlewares {
		b.routesToMiddlewares[route] = middlewares
	}

	return b
}

// WithConfig sets the configuration for the builder
func (b *Builder) WithConfig(c *config.APIConfig) *Builder {
	b.config = c
	return b
}

// WithRoute registers a route
func (b *Builder) WithRoute(name string, routeInit RouteFactory) *Builder {
	klog.Info("Registering route:", name)

	b.routeInits[name] = routeInit

	return b
}

// WithMiddleware registers a middleware to routes
func (b *Builder) WithMiddleware(name string, middlewareInit MiddlewareFactory, routes []string) *Builder {
	if _, exists := b.middlewareInits[name]; !exists {
		b.middlewareInits[name] = middlewareInit
	}

	for _, route := range routes {
		if _, exists := b.routesToMiddlewares[route]; !exists {
			b.routesToMiddlewares[route] = []string{}
		}

		exists := false

		for _, mwName := range b.routesToMiddlewares[route] {
			if mwName == name {
				// Middleware already registered for this route
				exists = true
				break
			}
		}

		if !exists {
			b.routesToMiddlewares[route] = append(b.routesToMiddlewares[route], name)
		}
	}

	return b
}

// WithGlobalMiddleware adds a global middleware that applies to all routes
func (b *Builder) WithGlobalMiddleware(middlewareInit MiddlewareFactory) *Builder {
	b.globalMiddlewaresInits = append(b.globalMiddlewaresInits, middlewareInit)
	return b
}

func (b *Builder) WithAcceleratorPlugins(plugins ...publicaccelerator.Plugin) *Builder {
	b.acceleratorPlugins = append(b.acceleratorPlugins, plugins...)

	return b
}

// Build creates and initializes all components
func (b *Builder) Build() (*App, error) {
	if b.config == nil {
		return nil, fmt.Errorf("config is required")
	}

	acceleratorManager, err := accelerator.NewManagerWithPlugins(b.acceleratorPlugins...)
	if err != nil {
		return nil, fmt.Errorf("initialize accelerator manager: %w", err)
	}

	middlewareOptions := &MiddlewareOptions{
		Config: b.config,
	}

	// Apply global middlewares to the gin engine
	for _, mw := range b.globalMiddlewaresInits {
		b.config.GinEngine.Use(mw(middlewareOptions))
	}

	middlewareHandleMap := make(map[string]gin.HandlerFunc)
	// initialize middleware handlers
	for name, factory := range b.middlewareInits {
		middlewareHandleMap[name] = factory(middlewareOptions)
	}

	// register static file serving middleware
	b.config.GinEngine.Use(static.Serve("/", static.LocalFile(b.config.StaticConfig.Dir, true)))
	b.config.GinEngine.NoRoute(spaFallback())

	// register health check endpoint
	b.config.GinEngine.GET("/health", func(c *gin.Context) {
		c.JSON(200, gin.H{"status": "ok"})
	})

	apiV1 := b.config.GinEngine.RouterGroup.Group("/api/v1")

	// Initialize route handlers
	for name, factory := range b.routeInits {
		middlewares := []gin.HandlerFunc{}

		if routeMiddlewares, exists := b.routesToMiddlewares[name]; exists {
			for _, mwName := range routeMiddlewares {
				if mw, exists := middlewareHandleMap[mwName]; exists {
					middlewares = append(middlewares, mw)
				} else {
					return nil, fmt.Errorf("middleware %s not found for route %s", mwName, name)
				}
			}
		}

		opts := &RouteOptions{
			AcceleratorManager: acceleratorManager,
			Config:             b.config,
			Group:              apiV1,
			Middlewares:        middlewares,
		}

		klog.Info("Initializing route:", name)

		err := factory(opts)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize route %s: %v", name, err)
		}
	}

	return NewApp(b.config), nil
}
