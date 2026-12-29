package gatewaypolicies

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/gatewaypolicy"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/internal/routes/proxies"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	writePermission = "gateway_policy:write"
	table           = "gateway_policies"
)

type handler struct {
	store           storage.Storage
	projectionStore storage.Storage
	storageURL      string
	builtinBaseURL  string
}

func Register(group *gin.RouterGroup, middlewares []gin.HandlerFunc, store storage.Storage, storageURL, builtinBaseURL string) {
	RegisterWithProjectionStore(group, middlewares, store, store, storageURL, builtinBaseURL)
}

func RegisterWithProjectionStore(group *gin.RouterGroup, middlewares []gin.HandlerFunc, store, projectionStore storage.Storage, storageURL, builtinBaseURL string) {
	h := handler{store: store, projectionStore: projectionStore, storageURL: storageURL, builtinBaseURL: builtinBaseURL}
	routes := group.Group("/gateway_policies", middlewares...)
	routes.GET("", h.list)
	routes.GET("/effective", h.effective)
	routes.PUT("", h.put)
	routes.DELETE("", h.remove)
}

func fail(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{"code": code, "message": message})
}

func decodeJSON(c *gin.Context, target any) error {
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(target); err != nil {
		return err
	}

	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected trailing JSON")
		}

		return err
	}

	return nil
}

func storageError(c *gin.Context, err error) {
	klog.Errorf("Gateway policy operation failed: %v", err)
	fail(c, http.StatusInternalServerError, "GATEWAY_POLICY_STORAGE_ERROR", "gateway policy operation failed")
}

var permissionClient = &http.Client{Timeout: 10 * time.Second}

// Use the caller's JWT for the permission hooks, including the API key's
// workspace restriction. Only the subsequent data operations use service_role.
func (h handler) allowed(c *gin.Context, workspace, permission string) (bool, error) {
	params := map[string]any{"user_uuid": c.GetString("user_id"), "required_permission": permission, "workspace": nil}
	if workspace != "" {
		params["workspace"] = workspace
	} else if _, isKey := middleware.GetPostgrestToken(c); isKey {
		return false, nil
	}

	body, err := json.Marshal(params)
	if err != nil {
		return false, err
	}

	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, h.storageURL+"/rpc/has_permission", bytes.NewReader(body))
	if err != nil {
		return false, err
	}

	proxies.CreatePostgrestAuthModifier(c)(req)
	req.Header.Set("Content-Type", "application/json")

	resp, err := permissionClient.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("has_permission returned %s", resp.Status)
	}

	var ok bool
	err = json.NewDecoder(resp.Body).Decode(&ok)

	return ok, err
}

func (h handler) authorize(c *gin.Context, s gatewaypolicy.Scope, permission string) bool {
	if err := s.Validate(); err != nil {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_SCOPE", err.Error())
		return false
	}

	ok, err := h.allowed(c, s.Workspace, permission)
	if err != nil {
		storageError(c, err)
		return false
	}

	if !ok {
		fail(c, http.StatusForbidden, "GATEWAY_POLICY_FORBIDDEN", "missing "+permission)
	}

	return ok
}

func (h handler) requireLive(c *gin.Context, table, name, workspace string) bool {
	filters := []storage.Filter{
		{Column: "metadata->>name", Operator: "eq", Value: name},
		{Column: "metadata->>deletion_timestamp", Operator: "is", Value: "null"},
	}
	if workspace != "" {
		filters = append(filters, storage.Filter{Column: "metadata->>workspace", Operator: "eq", Value: workspace})
	}

	n, err := h.store.Count(table, filters)
	if err != nil {
		storageError(c, err)
		return false
	}

	if n == 0 {
		fail(c, http.StatusNotFound, "GATEWAY_POLICY_TARGET_NOT_FOUND", "no live resource found in "+table)
	}

	return n > 0
}

func targetTable(kind string) string {
	if kind == gatewaypolicy.ExternalEndpoint {
		return storage.EXTERNAL_ENDPOINT_TABLE
	}

	return storage.ENDPOINT_TABLE
}

func (h handler) put(c *gin.Context) {
	var input struct {
		gatewaypolicy.Scope
		Chain apiChain[inputItem] `json:"chain"`
	}

	if err := decodeJSON(c, &input); err != nil {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_BODY", err.Error())
		return
	}

	if !h.authorize(c, input.Scope, writePermission) {
		return
	}

	if len(input.Chain.Ingress)+len(input.Chain.Request)+len(input.Chain.Response)+len(input.Chain.ResponseStream) == 0 {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_EMPTY_CHAIN", "provide a non-empty chain or use DELETE")
		return
	}

	if conflictingCredentials(input.Chain) {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_CHAIN", "credential and clear_credential cannot be set together")
		return
	}

	existing, err := h.query(input.Scope)
	if err != nil {
		storageError(c, err)
		return
	}

	var previous apiChain[intentItem]

	if len(existing) > 0 {
		if stored, decodeErr := existing[0].decode(); decodeErr == nil {
			previous = stored.Chain
		} else if recovered, ok := existing[0].decodeCredentials(); ok {
			previous = recovered
		}
	}

	chain := mergeCredentials(input.Chain, previous)
	normalized, compiled, err := NormalizeAndCompile(h.builtinBaseURL, input.Scope.Key(), chain)

	if err != nil {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_CHAIN", err.Error())
		return
	}

	if input.ScopeType != gatewaypolicy.Global && !h.requireLive(c, storage.WORKSPACE_TABLE, input.Workspace, "") {
		return
	}

	if input.ScopeType == gatewaypolicy.Route && !h.requireLive(c, targetTable(input.TargetKind), input.TargetName, input.Workspace) {
		return
	}

	params := input.Params()
	params["p_chain"] = normalized
	params["p_compiled_chain"] = compiled

	var saved GatewayPolicy
	if err := h.store.CallDatabaseFunction("upsert_gateway_policy", params, &saved); err != nil {
		storageError(c, err)
		return
	}

	c.JSON(http.StatusOK, redact(saved))
}

//nolint:wsl
func (h handler) remove(c *gin.Context) {
	if err := validateQueryKeys(c, "scope_type", "workspace", "target_kind", "target_name"); err != nil {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_SCOPE", err.Error())
		return
	}
	var scope gatewaypolicy.Scope
	if err := c.ShouldBindQuery(&scope); err != nil {
		fail(c, http.StatusBadRequest, "GATEWAY_POLICY_INVALID_SCOPE", err.Error())
		return
	}

	if !h.authorize(c, scope, writePermission) {
		return
	}

	if err := scope.Delete(h.store); err != nil {
		storageError(c, err)
		return
	}

	c.Status(http.StatusNoContent)
}
