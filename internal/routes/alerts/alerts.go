// Package alerts serves the Alertmanager-compatible alert ingest API.
package alerts

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/internal/routes/proxies"
	"github.com/neutree-ai/neutree/internal/utils/request"
)

// maxIngestBody bounds one ingest request; 1000 alerts fit with room to spare.
const maxIngestBody = 8 << 20

// RegisterIngestRoutes serves POST /alertmanager/api/v2/alerts, so a sender
// configured with <api>/api/v1/alertmanager as its Alertmanager URL reaches it.
// Alerts are recorded with the caller's identity; the RPC checks alert:create
// for each alert's workspace.
func RegisterIngestRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *proxies.Dependencies) {
	ingestGroup := group.Group("/alertmanager/api/v2")
	ingestGroup.Use(middlewares...)

	ingestGroup.POST("/alerts", handleIngest(deps))
}

func handleIngest(deps *proxies.Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		var posted []alert.PostableAlert

		decoder := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, maxIngestBody))
		if err := decoder.Decode(&posted); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "request body is too large"})
				return
			}

			c.JSON(http.StatusBadRequest, gin.H{"error": "the body must be a JSON array of alerts: " + err.Error()})

			return
		}

		records, err := alert.Prepare(posted)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}

		body, err := json.Marshal(alert.IngestParams(records, alert.SourceExternal))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to encode the alerts"})
			return
		}

		request.RestoreBody(c, body)
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.URL.RawQuery = ""

		proxies.CreatePostgrestProxyHandler(deps.StorageAccessURL, "rpc/ingest_alerts", proxies.CreatePostgrestAuthModifier(c))(c)
	}
}
