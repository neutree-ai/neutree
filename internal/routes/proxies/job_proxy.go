package proxies

import (
	"github.com/gin-gonic/gin"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// RegisterJobRoutes registers job routes
// No fields are masked for this resource
//
// Allowed methods: GET, POST, PATCH
// Disallowed methods:
//   - PUT: Not supported (use PATCH for updates)
//   - DELETE: Use deletion timestamp pattern instead
func RegisterJobRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	proxyGroup := group.Group("/jobs")
	proxyGroup.Use(middlewares...)

	handler := CreateStructProxyHandler[v1.Job](proxyGroup, deps, storage.JOB_TABLE)
	jobValidation := validateJob(deps.StorageAccessURL, deps.Storage)

	proxyGroup.GET("", handler)
	proxyGroup.POST("", jobValidation, handler)
	proxyGroup.PATCH("", jobValidation, handler)
}
