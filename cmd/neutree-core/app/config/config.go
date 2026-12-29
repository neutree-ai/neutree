package config

import (
	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/gateway"
	"github.com/neutree-ai/neutree/internal/leader"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/observability/logsink"
	"github.com/neutree-ai/neutree/internal/observability/manager"
	"github.com/neutree-ai/neutree/internal/registry"
	"github.com/neutree-ai/neutree/pkg/clustercache"
	"github.com/neutree-ai/neutree/pkg/kvcache"
	"github.com/neutree-ai/neutree/pkg/scheme"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// HealthzPath is served by every core replica for kubelet probes.
const HealthzPath = "/healthz"

type ControllerConfig struct {
	Workers              int
	EnableBuiltinEngines bool
}

type ClusterControllerConfig struct {
	DefaultClusterVersion string
	MetricsRemoteWriteURL string
}

// JobControllerConfig is what the job controller needs to let jobs upload
// artifacts to neutree-api.
type JobControllerConfig struct {
	JwtSecret      string
	APIExternalURL string
}

// ModelRegistryConfig is what this deployment provisions and offers in the way
// of model registries.
type ModelRegistryConfig struct {
	Builtin model_registry.BuiltinConfig
}

// LogSinkConfig is how LogSinks reach and are observed in Vector.
type LogSinkConfig struct {
	Syncer               logsink.Syncer
	MetricsURL           string
	TracePipelineEnabled bool
}

type ServerConfig struct {
	Port int
	Host string
}

type CoreConfig struct {
	ClusterCacheProviders   *clustercache.Providers
	KVCacheProviders        kvcache.Providers
	ObjectStorage           storage.ObjectStorage
	Storage                 storage.Storage
	ImageService            registry.ImageService
	RepositoryService       registry.RepositoryService
	Gateway                 gateway.Gateway
	AcceleratorManager      accelerator.Manager
	ObsCollectConfigManager manager.ObsCollectConfigManager
	GinEngine               *gin.Engine
	AuthClient              auth.Client

	// LeaderElector gates background work; nil means always leader.
	LeaderElector leader.Elector

	// LeaseCleaner deletes Leases left by dead holders; nil when leases are
	// kept in process.
	LeaseCleaner *lease.Kubernetes

	// global controller configs
	ControllerConfig *ControllerConfig

	// cluster controller specific config
	ClusterControllerConfig *ClusterControllerConfig

	// job controller specific config
	JobControllerConfig *JobControllerConfig

	// core server config
	ServerConfig *ServerConfig

	// model registry provisioning config
	ModelRegistryConfig *ModelRegistryConfig

	// log sink delivery config
	LogSinkConfig *LogSinkConfig

	// NewAlertRules builds the alert rules of one leadership term, so their
	// state starts empty with each term. probesReady closes once the gateway
	// is initialized; only rules that probe through it wait for it.
	NewAlertRules func(probesReady <-chan struct{}) []alert.Rule
	// AlertOptions configure notification delivery.
	AlertOptions alert.Options

	Scheme *scheme.Scheme
}
