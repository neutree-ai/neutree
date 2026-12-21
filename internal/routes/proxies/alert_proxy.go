package proxies

import (
	"encoding/json"
	"net/http"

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
	validation := validateAlertReceiver()

	proxyGroup.GET("", handler)
	proxyGroup.POST("", validation, handler)
	proxyGroup.PATCH("", validation, handler)
}

const alertReceiverCACertInvalidCode = "10365"

// validateAlertReceiver parses spec.webhook.ca_cert, which the database
// trigger only checks for a PEM header. Everything else is left to the trigger.
func validateAlertReceiver() gin.HandlerFunc {
	return func(c *gin.Context) {
		if err := checkAlertReceiverPayload(c.Request); err != nil {
			rejectValidation(c, err)
			return
		}

		c.Next()
	}
}

func checkAlertReceiverPayload(req *http.Request) *validationError {
	body, err := readAndRestoreBody(req)
	if err != nil {
		return &validationError{Code: alertReceiverCACertInvalidCode, Message: "failed to read request body"}
	}

	var payload struct {
		Spec *struct {
			Webhook *v1.AlertReceiverWebhookSpec `json:"webhook"`
		} `json:"spec"`
	}

	// A body this cannot decode is left for the database to reject.
	if json.Unmarshal(body, &payload) != nil || payload.Spec == nil {
		return nil
	}

	if err := payload.Spec.Webhook.ValidateCACert(); err != nil {
		return &validationError{
			Code:    alertReceiverCACertInvalidCode,
			Message: "spec.webhook.ca_cert must hold PEM certificates",
			Hint:    err.Error(),
		}
	}

	return nil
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
