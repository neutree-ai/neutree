package gatewaypolicies

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/gatewaypolicy"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/pkg/storage"
)

func (h handler) query(scope gatewaypolicy.Scope) ([]storedGatewayPolicy, error) {
	var filters []storage.Filter

	for column, value := range map[string]string{
		"scope_type": scope.ScopeType, "workspace": scope.Workspace,
		"target_kind": scope.TargetKind, "target_name": scope.TargetName,
	} {
		if value != "" {
			filters = append(filters, storage.Filter{Column: column, Operator: "eq", Value: value})
		}
	}

	var policies []storedGatewayPolicy
	err := h.store.GenericQuery(table, "*", filters, &policies)

	return policies, err
}

//nolint:wsl
func (h handler) list(c *gin.Context) {
	if err := validateQueryKeys(c, "scope_type", "workspace", "target_kind", "target_name"); err != nil {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_SCOPE", err.Error())
		return
	}
	var filter gatewaypolicy.Scope
	if err := c.ShouldBindQuery(&filter); err != nil || filter.Workspace == "_all_" {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_SCOPE", "invalid policy filters")
		return
	}
	if filter.ScopeType != "" && filter.ScopeType != gatewaypolicy.Global && filter.ScopeType != gatewaypolicy.Workspace && filter.ScopeType != gatewaypolicy.Route {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_SCOPE", "invalid scope_type")
		return
	}
	if filter.TargetKind != "" && filter.TargetKind != gatewaypolicy.Endpoint && filter.TargetKind != gatewaypolicy.ExternalEndpoint {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_SCOPE", "invalid target_kind")
		return
	}

	policies, err := h.query(filter)
	if err != nil {
		storageError(c, err)
		return
	}

	visible := make([]policyResponse, 0, len(policies))
	grants := make(map[string]bool)

	for _, stored := range policies {
		// The global row is the only row with a NULL workspace.
		allowed, checked := grants[stored.Workspace]
		if !checked {
			allowed, err = h.allowed(c, stored.Workspace, "gateway_policy:read")
			if err != nil {
				storageError(c, err)
				return
			}

			grants[stored.Workspace] = allowed
		}

		if allowed {
			p, err := stored.decode()
			if err != nil {
				klog.Errorf("Skipping gateway policy %d: cannot decode intent", stored.ID)
				continue
			}
			visible = append(visible, redact(p))
		}
	}

	c.JSON(http.StatusOK, visible)
}

//nolint:wsl
func validateQueryKeys(c *gin.Context, allowed ...string) error {
	known := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		known[key] = true
	}
	for key := range c.Request.URL.Query() {
		if !known[key] {
			return fmt.Errorf("unknown query parameter %q", key)
		}
	}
	return nil
}

type scopeCount struct {
	Scope string `json:"scope"`
	Count int    `json:"count"`
}

type compiledPolicyEntry struct {
	Key     string          `json:"key"`
	Payload json.RawMessage `json:"payload"`
}

//nolint:wsl
func (h handler) effective(c *gin.Context) {
	if err := validateQueryKeys(c, "workspace", "kind", "name"); err != nil {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_SCOPE", err.Error())
		return
	}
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

	scopes := []gatewaypolicy.Scope{
		{ScopeType: gatewaypolicy.Global},
		{ScopeType: gatewaypolicy.Workspace, Workspace: route.Workspace},
		route,
	}

	keys := make([]string, len(scopes))
	for index, scope := range scopes {
		keys[index] = scope.Key()
	}
	filters := []storage.Filter{
		{Column: "resource", Operator: "eq", Value: "policy"},
		{Column: "key", Operator: "in", Value: "(" + strings.Join(keys, ",") + ")"},
	}
	var entries []compiledPolicyEntry
	if err := h.projectionStore.GenericQuery("config_entries", "key,payload", filters, &entries); err != nil {
		storageError(c, err)
		return
	}
	byKey := make(map[string]json.RawMessage, len(entries))
	for _, entry := range entries {
		byKey[entry.Key] = entry.Payload
	}

	for _, scope := range scopes {
		payload, ok := byKey[scope.Key()]
		if !ok {
			continue
		}
		var chain state.PolicyChain
		if err := json.Unmarshal(payload, &chain); err != nil {
			klog.Errorf("Skipping gateway policy projection %q: cannot decode compiled policy", scope.Key())
			continue
		}
		for _, stage := range state.PolicyStages() {
			if n := len(chain.Stage(stage)); n > 0 {
				stages[stage] = append(stages[stage], scopeCount{Scope: scope.ScopeType, Count: n})
			}
		}
	}

	c.JSON(http.StatusOK, gin.H{"stages": stages})
}
