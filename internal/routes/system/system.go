package system

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/pkg/accelerator"
	"github.com/neutree-ai/neutree/pkg/clustercache"
)

// Dependencies defines the dependencies for system handlers
type Dependencies struct {
	AcceleratorCapabilities map[string]accelerator.Capabilities
	ReservedNodeLabelKeys   []string
	ClusterCacheProviders   *clustercache.Providers
	GrafanaURL              string
	// Version is the application version
	Version string
	// AuthConfig is the JWT authentication configuration (required)
	AuthConfig middleware.AuthConfig
}

// SystemInfo represents the system information response
type SystemInfo struct {
	Capabilities Capabilities `json:"capabilities"`
	// GrafanaURL is the URL to access Grafana dashboard
	GrafanaURL string `json:"grafana_url,omitempty"`
	// Version is the application version
	Version string `json:"version,omitempty"`
}

// Capabilities describes optional integrations present in this distribution.
type Capabilities struct {
	Accelerators          map[string]accelerator.Capabilities `json:"accelerators"`
	ReservedNodeLabels    []string                            `json:"reserved_node_labels"`
	ClusterCacheProviders []string                            `json:"cluster_cache_providers"`
}

func RegisterSystemRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	systemGroup := group.Group("/system")

	systemGroup.Use(middlewares...)
	systemGroup.GET("/info", handleSystemInfo(deps))
}

// handleSystemInfo returns system information including URLs to monitoring services
func handleSystemInfo(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		info := SystemInfo{
			Capabilities: Capabilities{
				Accelerators:          deps.AcceleratorCapabilities,
				ReservedNodeLabels:    deps.ReservedNodeLabelKeys,
				ClusterCacheProviders: deps.ClusterCacheProviders.Names(),
			},
			GrafanaURL: deps.GrafanaURL,
			Version:    deps.Version,
		}

		c.JSON(http.StatusOK, info)
	}
}
