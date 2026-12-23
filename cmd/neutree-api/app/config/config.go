package config

import (
	"time"

	"github.com/neutree-ai/neutree/pkg/clustercache"

	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lifecycle"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/pkg/kvcache"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// ServerConfig holds server configuration
type ServerConfig struct {
	Port int
	Host string
}

// StaticConfig holds static file serving configuration
type StaticConfig struct {
	Dir string
}

// APIConfig holds the main API configuration
type APIConfig struct {
	// ClusterCacheProviders is set only by distributions that install a cache provider.
	ClusterCacheProviders *clustercache.Providers
	KVCacheProviders      kvcache.Providers
	// Core dependencies
	Storage storage.Storage
	// Leases coordinate work across neutree-api replicas.
	Leases *lease.Client
	// Stopper is stopped when the server starts to shut down, before it drains
	// requests; Run then waits for the work registered with it. Nil disables both.
	Stopper    *lifecycle.Stopper
	GinEngine  *gin.Engine
	AuthConfig middleware.AuthConfig

	// Server configuration
	ServerConfig *ServerConfig
	StaticConfig *StaticConfig

	// PublicRegistryQueryCacheTTL is how long a public model registry's query
	// results are reused. Zero uses the model registry package's default.
	PublicRegistryQueryCacheTTL time.Duration

	// UploadStreams caps the model upload PATCHes this process serves at once.
	// Zero uses the models package's default.
	UploadStreams int

	// External services
	StorageAccessURL        string
	CalloutBuiltinBaseURL   string
	AuthEndpoint            string
	GrafanaURL              string
	AITraceStoreURL         string
	ExtraAcceleratorMetrics []string
	ExtraAcceleratorLabels  []string
	MetricsURL              string
	Version                 string
}
