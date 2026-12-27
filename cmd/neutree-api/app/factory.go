package app

import (
	"fmt"

	"github.com/gin-gonic/gin"
	"github.com/supabase-community/gotrue-go"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/neutree-ai/neutree/cmd/neutree-api/app/config"
	"github.com/neutree-ai/neutree/internal/accelerator"
	internalauth "github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/registry"
	"github.com/neutree-ai/neutree/internal/routes/auth"
	"github.com/neutree-ai/neutree/internal/routes/benchmarks"
	"github.com/neutree-ai/neutree/internal/routes/billing"
	"github.com/neutree-ai/neutree/internal/routes/clusters"
	"github.com/neutree-ai/neutree/internal/routes/credentials"
	"github.com/neutree-ai/neutree/internal/routes/datasets"
	"github.com/neutree-ai/neutree/internal/routes/gatewaypolicies"
	"github.com/neutree-ai/neutree/internal/routes/grafana"
	"github.com/neutree-ai/neutree/internal/routes/images"
	"github.com/neutree-ai/neutree/internal/routes/jobs"
	"github.com/neutree-ai/neutree/internal/routes/logs"
	"github.com/neutree-ai/neutree/internal/routes/models"
	"github.com/neutree-ai/neutree/internal/routes/proxies"
	"github.com/neutree-ai/neutree/internal/routes/system"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/storage"
)

type Middleware gin.HandlerFunc

func registerGatewayPolicies(opts *RouteOptions) error {
	gatewayStore, err := storage.New(storage.Options{
		AccessURL: opts.Config.StorageAccessURL,
		Scheme:    "neutree_gateway",
		JwtSecret: opts.Config.AuthConfig.JwtSecret,
	})
	if err != nil {
		return fmt.Errorf("failed to init gateway policy projection storage: %w", err)
	}

	gatewaypolicies.Register(opts.Group, opts.Middlewares, opts.Config.Storage, gatewayStore,
		opts.Config.StorageAccessURL, opts.Config.CalloutBuiltinBaseURL)

	return nil
}

type RouteFactory func(deps *RouteOptions) error

type RouteOptions struct {
	AcceleratorManager accelerator.CapabilityManager
	Config             *config.APIConfig
	Group              *gin.RouterGroup
	Middlewares        []gin.HandlerFunc
}

type ModelRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *models.Dependencies)

func ModelsRouteFactory(register ModelRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &models.Dependencies{
			Storage:    deps.Config.Storage,
			AuthConfig: deps.Config.AuthConfig,
			// One cache per process, built here so that every model route shares
			// it: the handler that invalidates it has to be looking at the same
			// entries as the handler that filled it.
			QueryCache: model_registry.NewQueryCache(deps.Config.PublicRegistryQueryCacheTTL),
			Leases:     deps.Config.Leases,
			Stopper:    deps.Config.Stopper,

			UploadStreams: deps.Config.UploadStreams,
		})

		return nil
	}
}

type ProxyRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *proxies.Dependencies)

func ProxiesRouteFactory(register ProxyRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &proxies.Dependencies{
			AcceleratorManager:    deps.AcceleratorManager,
			ClusterCacheProviders: deps.Config.ClusterCacheProviders,
			KVCacheProviders:      deps.Config.KVCacheProviders,
			Storage:               deps.Config.Storage,
			StorageAccessURL:      deps.Config.StorageAccessURL,
			AuthEndpoint:          deps.Config.AuthEndpoint,
			AuthConfig:            deps.Config.AuthConfig,
			ImageService:          registry.NewImageService(),
		})

		return nil
	}
}

type SystemRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *system.Dependencies)

func SystemRouteFactory(register SystemRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		proxy, err := grafana.NewProxy(deps.Config.GrafanaURL)
		if err != nil {
			return err
		}

		systemDeps := &system.Dependencies{
			AcceleratorCapabilities: deps.AcceleratorManager.GetCapabilities(),
			ReservedNodeLabels:      sets.List(accelerator.ReservedNodeLabels(deps.AcceleratorManager)),
			ClusterCacheProviders:   deps.Config.ClusterCacheProviders,
			Version:                 deps.Config.Version,
			AuthConfig:              deps.Config.AuthConfig,
		}

		if proxy != nil {
			grafana.RegisterRoutes(deps.Group, proxy)
			systemDeps.GrafanaURL = grafana.ProxyPath
		}

		register(deps.Group, deps.Middlewares, systemDeps)

		return nil
	}
}

type AuthRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *auth.Dependencies)

func AuthRouteFactory(register AuthRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		jwtToken, err := storage.CreateServiceToken(deps.Config.AuthConfig.JwtSecret)
		if err != nil {
			return err
		}

		authClient := gotrue.New("", "").WithCustomGoTrueURL(deps.Config.AuthEndpoint).WithToken(*jwtToken)

		authDeps := &auth.Dependencies{
			AuthEndpoint: deps.Config.AuthEndpoint,
			AuthConfig:   deps.Config.AuthConfig,
			Storage:      deps.Config.Storage,
			AuthClient:   authClient,
		}

		// LDAP and OIDC logins read their identity sources from the database.
		authDeps.Sources, err = auth.NewLoginSources(deps.Config.Storage, deps.Config.AuthConfig.JwtSecret)
		if err != nil {
			return fmt.Errorf("init identity source logins: %w", err)
		}

		authDeps.Sessions = internalauth.NewSessionIssuer(deps.Config.AuthEndpoint, *jwtToken)

		register(deps.Group, deps.Middlewares, authDeps)

		return nil
	}
}

type CredentialsRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *credentials.Dependencies)

func CredentialsRouteFactory(register CredentialsRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &credentials.Dependencies{
			Storage:          deps.Config.Storage,
			StorageAccessURL: deps.Config.StorageAccessURL,
		})

		return nil
	}
}

type ClustersRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *clusters.Dependencies)

type ImagesRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *images.Dependencies)

func ImagesRouteFactory(register ImagesRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &images.Dependencies{
			Storage:           deps.Config.Storage,
			ImageService:      registry.NewImageService(),
			RepositoryService: registry.NewRepositoryService(),
		})

		return nil
	}
}

func ClustersRouteFactory(register ClustersRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &clusters.Dependencies{
			Storage:      deps.Config.Storage,
			ImageService: registry.NewImageService(),
		})

		return nil
	}
}

type LogsRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *logs.Dependencies)

func LogsRouteFactory(register LogsRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &logs.Dependencies{
			Storage:         deps.Config.Storage,
			HTTPClient:      &util.DefaultHTTPClient{},
			K8sClient:       &util.DefaultK8sClient{},
			AITraceStoreURL: deps.Config.AITraceStoreURL,
			JwtSecret:       deps.Config.AuthConfig.JwtSecret,
		})

		return nil
	}
}

type BillingRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *billing.Dependencies)

func BillingRouteFactory(register BillingRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &billing.Dependencies{
			Storage:          deps.Config.Storage,
			StorageAccessURL: deps.Config.StorageAccessURL,
		})

		return nil
	}
}

type JobsRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *jobs.Dependencies)

func JobsRouteFactory(register JobsRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &jobs.Dependencies{
			Storage:   deps.Config.Storage,
			JwtSecret: deps.Config.AuthConfig.JwtSecret,
		})

		return nil
	}
}

type DatasetsRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *datasets.Dependencies)

func DatasetsRouteFactory(register DatasetsRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &datasets.Dependencies{Storage: deps.Config.Storage})

		return nil
	}
}

type BenchmarksRegisterFunc func(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *benchmarks.Dependencies)

func BenchmarksRouteFactory(register BenchmarksRegisterFunc) RouteFactory {
	return func(deps *RouteOptions) error {
		register(deps.Group, deps.Middlewares, &benchmarks.Dependencies{
			Storage:   deps.Config.Storage,
			JwtSecret: deps.Config.AuthConfig.JwtSecret,
		})

		return nil
	}
}

type MiddlewareOptions struct {
	Config *config.APIConfig
}

type MiddlewareRegisterFunc func(deps middleware.Dependencies) gin.HandlerFunc

type MiddlewareFactory func(deps *MiddlewareOptions) gin.HandlerFunc

func CommonMiddlewareFactory(register MiddlewareRegisterFunc) MiddlewareFactory {
	return func(deps *MiddlewareOptions) gin.HandlerFunc {
		return register(middleware.Dependencies{
			Config:  deps.Config.AuthConfig,
			Storage: deps.Config.Storage,
		})
	}
}
