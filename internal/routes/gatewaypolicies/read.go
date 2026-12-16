package gatewaypolicies

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/internal/gatewaypolicy"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/pkg/storage"
)

func (h handler) query(scope gatewaypolicy.Scope) ([]GatewayPolicy, error) {
	var filters []storage.Filter

	for column, value := range map[string]string{
		"scope_type": scope.ScopeType, "workspace": scope.Workspace,
		"target_kind": scope.TargetKind, "target_name": scope.TargetName,
	} {
		if value != "" {
			filters = append(filters, storage.Filter{Column: column, Operator: "eq", Value: value})
		}
	}

	var policies []GatewayPolicy
	err := h.store.GenericQuery(table, "*", filters, &policies)

	return policies, err
}

func (h handler) list(c *gin.Context) {
	var filter gatewaypolicy.Scope
	if err := c.ShouldBindQuery(&filter); err != nil || filter.Workspace == "_all_" {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_SCOPE", "invalid policy filters")
		return
	}

	policies, err := h.query(filter)
	if err != nil {
		storageError(c, err)
		return
	}

	visible := make([]policyResponse, 0, len(policies))
	grants := make(map[string]bool)

	for _, p := range policies {
		// The global row is the only row with a NULL workspace.
		allowed, checked := grants[p.Workspace]
		if !checked {
			allowed, err = h.allowed(c, p.Workspace, "gateway_policy:read")
			if err != nil {
				storageError(c, err)
				return
			}

			grants[p.Workspace] = allowed
		}

		if allowed {
			visible = append(visible, redact(p))
		}
	}

	c.JSON(http.StatusOK, visible)
}

type scopeCount struct {
	Scope string `json:"scope"`
	Count int    `json:"count"`
}

func (h handler) effective(c *gin.Context) {
	route := gatewaypolicy.Scope{
		ScopeType: gatewaypolicy.Route, Workspace: c.Query("workspace"),
		TargetKind: c.Query("kind"), TargetName: c.Query("name"),
	}
	permission := "endpoint:read"

	if route.TargetKind == gatewaypolicy.ExternalEndpoint {
		permission = "external_endpoint:read"
	}

	if !h.authorize(c, route, permission) || !h.requireLive(c, targetTable(route.TargetKind), route.TargetName, route.Workspace) {
		return
	}

	stages := make(map[string][]scopeCount)
	for _, stage := range state.PolicyStages() {
		stages[stage] = []scopeCount{}
	}

	for _, scope := range []gatewaypolicy.Scope{
		{ScopeType: gatewaypolicy.Global},
		{ScopeType: gatewaypolicy.Workspace, Workspace: route.Workspace},
		route,
	} {
		rows, err := h.query(scope)
		if err != nil {
			storageError(c, err)
			return
		}

		for _, row := range rows {
			for stage := range stages {
				if n := len(row.Chain.Stage(stage)); n > 0 {
					stages[stage] = append(stages[stage], scopeCount{Scope: scope.ScopeType, Count: n})
				}
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{"stages": stages})
}
