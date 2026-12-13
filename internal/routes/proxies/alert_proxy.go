package proxies

import (
	"github.com/gin-gonic/gin"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// RegisterAlertReceiverRoutes registers AlertReceiver routes. The webhook
// secret (api:"-") is masked on reads and backfilled on PATCH.
//
// Allowed methods: GET, POST, PATCH
func RegisterAlertReceiverRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	proxyGroup := group.Group("/alert_receivers")
	proxyGroup.Use(middlewares...)

	handler := CreateStructProxyHandler[v1.AlertReceiver](proxyGroup, deps, storage.ALERT_RECEIVER_TABLE)

	proxyGroup.GET("", handler)
	proxyGroup.POST("", handler)
	proxyGroup.PATCH("", handler)
}

// RegisterAlertRoutes registers the read-only alert routes; alerts are written
// through the ingest API and neutree-core only.
//
// Allowed methods: GET
func RegisterAlertRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	proxyGroup := group.Group("/alerts")
	proxyGroup.Use(middlewares...)

	proxyGroup.GET("", CreateStructProxyHandler[storage.Alert](proxyGroup, deps, storage.ALERT_TABLE))
}
