package options

import (
	"fmt"

	"github.com/gin-gonic/gin"
	"github.com/spf13/pflag"
	"k8s.io/client-go/rest"
	"k8s.io/klog"

	"github.com/neutree-ai/neutree/cmd/neutree-api/app/config"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lifecycle"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/internal/routes"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/internal/version"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// Options holds all configuration options for the API server
type Options struct {
	Server   *ServerOptions
	Storage  *StorageOptions
	API      *APIOptions
	External *ExternalOptions
}

// NewOptions creates new options with default values
func NewOptions() *Options {
	return &Options{
		Server:   NewServerOptions(),
		Storage:  NewStorageOptions(),
		API:      NewAPIOptions(),
		External: NewExternalOptions(),
	}
}

// AddFlags adds flags for all options structs to the given FlagSet
func (o *Options) AddFlags(fs *pflag.FlagSet) {
	o.Server.AddFlags(fs)
	o.Storage.AddFlags(fs)
	o.API.AddFlags(fs)
	o.External.AddFlags(fs)
}

// Validate validates all options
func (o *Options) Validate() error {
	if err := o.Server.Validate(); err != nil {
		return fmt.Errorf("server options validation failed: %w", err)
	}

	if err := o.Storage.Validate(); err != nil {
		return fmt.Errorf("storage options validation failed: %w", err)
	}

	if err := o.API.Validate(); err != nil {
		return fmt.Errorf("api options validation failed: %w", err)
	}

	if err := o.External.Validate(); err != nil {
		return fmt.Errorf("external options validation failed: %w", err)
	}

	return nil
}

// Config converts options to API configuration
func (o *Options) Config() (*config.APIConfig, error) {
	// Initialize storage
	s, err := storage.New(storage.Options{
		AccessURL: o.Storage.AccessURL,
		Scheme:    "api",
		JwtSecret: o.Storage.JwtSecret,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to init storage: %w", err)
	}

	// Same backend choice as neutree-core's lease cleanup: in a pod an unknown
	// namespace or a broken in-cluster config fails startup.
	leaseBackend, err := lease.NewBackend(rest.InClusterConfig, util.CurrentNamespace(""))
	if err != nil {
		return nil, fmt.Errorf("failed to init leases: %w", err)
	}

	// Set gin mode
	gin.SetMode(o.API.GinMode)

	// Create gin engine
	engine := gin.Default()

	// A public model registry names its models "org/model", so the router has to
	// match on the escaped path. See routes.ConfigureEngine for what that changes
	// across the whole API and what it does not.
	routes.ConfigureEngine(engine)

	// Configure JWT authentication
	authConfig := middleware.AuthConfig{
		JwtSecret: o.Storage.JwtSecret,
	}

	// The Grafana panel will be embedded in the UI, so we need to try converting it to an externally accessible address.
	grafanaExternalURL, err := util.GetExternalAccessUrl(o.External.GrafanaURL)
	if err != nil {
		return nil, fmt.Errorf("failed to get grafana external url: %w", err)
	}

	klog.Infof("Transformed grafana external url: %s", grafanaExternalURL)

	return &config.APIConfig{
		Storage:    s,
		Leases:     lease.NewClient(leaseBackend),
		Stopper:    lifecycle.NewStopper(),
		GinEngine:  engine,
		AuthConfig: authConfig,

		ServerConfig: &config.ServerConfig{
			Port: o.Server.Port,
			Host: o.Server.Host,
		},

		StaticConfig: &config.StaticConfig{
			Dir: o.API.StaticDir,
		},

		PublicRegistryQueryCacheTTL: o.API.PublicRegistryQueryCacheTTL,
		UploadStreams:               o.API.UploadStreams,

		StorageAccessURL:      o.Storage.AccessURL,
		CalloutBuiltinBaseURL: o.API.CalloutBuiltinBaseURL,
		AuthEndpoint:          o.External.AuthEndpoint,
		GrafanaURL:            grafanaExternalURL,
		AITraceStoreURL:       o.External.AITraceStoreURL,
		MetricsURL:            o.External.MetricsURL,
		Version:               version.Get().AppVersion,
	}, nil
}
