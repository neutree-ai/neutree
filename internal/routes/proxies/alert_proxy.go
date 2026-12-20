package proxies

import (
	"github.com/gin-gonic/gin"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// RegisterAlertReceiverRoutes registers routes for the global AlertReceiver
// resource. The webhook secret (api:"-") is write-only: the database stores it
// encrypted and keeps it when a write leaves it out. Deletion is a soft delete
// through PATCH.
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

// RegisterAlertRoutes registers the read-only alert routes; only neutree-core
// writes alerts, through RPCs.
//
// Allowed methods: GET
func RegisterAlertRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	proxyGroup := group.Group("/alerts")
	proxyGroup.Use(middlewares...)

	proxyGroup.GET("", CreateStructProxyHandler[storage.Alert](proxyGroup, deps, storage.ALERT_TABLE))
}
