// Package alerts serves the list of alert rules built into neutree-core.
package alerts

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/internal/alert/rules"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/internal/routes/proxies"
)

// RegisterRuleRoutes serves GET /alert-rules, the rules built into
// neutree-core. It cannot tell whether core turned a rule on.
func RegisterRuleRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *proxies.Dependencies) {
	ruleGroup := group.Group("/alert-rules")
	ruleGroup.Use(middlewares...)
	ruleGroup.Use(middleware.RequirePermission("alert:read", middleware.PermissionDependencies{Storage: deps.Storage}))

	ruleGroup.GET("", handleListRules(rules.Builtin()))
}

func handleListRules(list []alert.RuleInfo) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.JSON(http.StatusOK, list)
	}
}
