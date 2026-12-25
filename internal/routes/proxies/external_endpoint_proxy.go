package proxies

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/utils"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const defaultWorkspace = "default"

// RegisterExternalEndpointRoutes registers external endpoint routes
// The auth.credential field is masked in API responses (api:"-" tag)
//
// Allowed methods: GET, POST, PATCH
// Disallowed methods:
//   - PUT: Not supported (use PATCH for updates)
//   - DELETE: Use deletion timestamp pattern instead
func RegisterExternalEndpointRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	proxyGroup := group.Group("/external_endpoints")
	proxyGroup.Use(middlewares...)

	handler := CreateStructProxyHandler[v1.ExternalEndpoint](proxyGroup, deps, storage.EXTERNAL_ENDPOINT_TABLE)
	externalEndpointValidation := validateExternalEndpoint(deps.StorageAccessURL)

	// Only register allowed methods
	proxyGroup.GET("", handler)
	proxyGroup.POST("", externalEndpointValidation, handler)
	proxyGroup.PATCH("", externalEndpointValidation, handler)

	// Test connectivity endpoint
	proxyGroup.POST("/test_connectivity", handleTestConnectivity(deps))
}

// testConnectivityRequest is the request body for the test connectivity endpoint.
// Exactly one of Upstream or EndpointRef must be set.
type testConnectivityRequest struct {
	Upstream    *v1.ExternalEndpointUpstreamSpec `json:"upstream,omitempty"`
	Auth        *v1.ExternalEndpointAuthSpec     `json:"auth,omitempty"`
	EndpointRef *string                          `json:"endpoint_ref,omitempty"`
	Workspace   *string                          `json:"workspace,omitempty"`
	// Name is the external endpoint name, used to backfill credentials in edit mode
	// when the auth credential is not provided in the request.
	Name *string `json:"name,omitempty"`
	// StoredUpstreamURL is the original upstream URL from the stored EE, used to
	// identify which upstream entry to backfill credentials from when the URL has been modified.
	StoredUpstreamURL *string `json:"stored_upstream_url,omitempty"`
}

// testConnectivityResponse is the response body for the test connectivity endpoint.
type testConnectivityResponse struct {
	Success   bool     `json:"success"`
	LatencyMs int64    `json:"latency_ms,omitempty"`
	Models    []string `json:"models,omitempty"`
	Error     string   `json:"error,omitempty"`
}

func handleTestConnectivity(deps *Dependencies) gin.HandlerFunc {
	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
		},
	}

	return func(c *gin.Context) {
		var req testConnectivityRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, testConnectivityResponse{
				Success: false,
				Error:   "invalid request body: " + err.Error(),
			})

			return
		}

		modelsURL, urlErr := resolveModelsURL(deps, &req)
		if urlErr != nil {
			c.JSON(http.StatusBadRequest, testConnectivityResponse{
				Success: false,
				Error:   urlErr.Error(),
			})

			return
		}

		httpReq, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, modelsURL, nil)
		if err != nil {
			c.JSON(http.StatusBadRequest, testConnectivityResponse{
				Success: false,
				Error:   "invalid upstream URL: " + err.Error(),
			})

			return
		}

		// Backfill credential from stored EE when auth credential is empty (edit mode).
		// Only for external upstream requests; endpoint_ref requests don't need credential backfill.
		if req.Upstream != nil && req.Auth != nil && req.Auth.Credential == "" && req.Name != nil && *req.Name != "" {
			backfillAuthCredential(c, deps, &req)
		}

		if req.Auth != nil && req.Auth.Credential != "" {
			httpReq.Header.Set("Authorization", req.Auth.AuthHeaderValue())
		}

		if req.Upstream != nil && slices.Contains(req.Upstream.ResolveSupportedProtocols(), v1.ProtocolAnthropicMessages) {
			httpReq.Header.Set("Anthropic-Version", "2023-06-01")
		}

		start := time.Now()
		ids, err := utils.FetchModelIDs(client, httpReq)
		latencyMs := time.Since(start).Milliseconds()

		if err != nil {
			c.JSON(http.StatusOK, testConnectivityResponse{
				Success:   false,
				LatencyMs: latencyMs,
				Error:     err.Error(),
			})

			return
		}

		models := make([]string, 0, len(ids))

		for _, id := range ids {
			if id != "" {
				models = append(models, id)
			}
		}

		if len(models) == 0 {
			c.JSON(http.StatusOK, testConnectivityResponse{
				Success:   false,
				LatencyMs: latencyMs,
				Error:     "upstream response is not a valid OpenAI-compatible model list: no models found in response",
			})

			return
		}

		c.JSON(http.StatusOK, testConnectivityResponse{
			Success:   true,
			LatencyMs: latencyMs,
			Models:    models,
		})
	}
}

// resolveModelsURL builds the /models URL to probe.
// Root upstream URLs use /v1/models. A configured base path supplies the version.
// For endpoint refs: {scheme}://{host}:{port}/{workspace}/{name}/v1/models
func resolveModelsURL(deps *Dependencies, req *testConnectivityRequest) (string, error) {
	hasUpstream := req.Upstream != nil && req.Upstream.URL != ""
	hasEndpointRef := req.EndpointRef != nil && *req.EndpointRef != ""

	if !hasUpstream && !hasEndpointRef {
		return "", fmt.Errorf("either upstream.url or endpoint_ref is required")
	}

	if hasUpstream && hasEndpointRef {
		return "", fmt.Errorf("upstream and endpoint_ref are mutually exclusive")
	}

	if hasUpstream {
		if err := v1.ValidateSupportedProtocols(req.Upstream.SupportedProtocols); err != nil {
			return "", fmt.Errorf("upstream.supported_protocols: %w", err)
		}

		base, err := url.Parse(req.Upstream.URL)
		if err != nil {
			return "", fmt.Errorf("invalid upstream URL")
		}

		if strings.TrimRight(base.Path, "/") == "" {
			return base.JoinPath("v1", "models").String(), nil
		}

		return base.JoinPath("models").String(), nil
	}

	// Resolve endpoint ref
	workspace := defaultWorkspace
	if req.Workspace != nil && *req.Workspace != "" {
		workspace = *req.Workspace
	}

	endpointName := *req.EndpointRef

	endpoints, err := deps.Storage.ListEndpoint(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(endpointName)},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to look up endpoint %s: %w", endpointName, err)
	}

	if len(endpoints) == 0 {
		return "", fmt.Errorf("endpoint %s not found in workspace %s", endpointName, workspace)
	}

	ep := &endpoints[0]

	clusters, err := deps.Storage.ListCluster(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(ep.Spec.Cluster)},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to look up cluster %s: %w", ep.Spec.Cluster, err)
	}

	if len(clusters) == 0 {
		return "", fmt.Errorf("cluster %s not found for endpoint %s", ep.Spec.Cluster, endpointName)
	}

	serviceURL, err := utils.FormatServiceURL(&clusters[0], ep)
	if err != nil {
		return "", fmt.Errorf("failed to get cluster serve address: %w", err)
	}

	return serviceURL + "/v1/models", nil
}

// backfillAuthCredential fetches the stored external endpoint and backfills
// the auth credential when it's missing from the request (edit mode scenario).
func backfillAuthCredential(c *gin.Context, deps *Dependencies, req *testConnectivityRequest) {
	workspace := defaultWorkspace
	if req.Workspace != nil && *req.Workspace != "" {
		workspace = *req.Workspace
	}

	// Check that the caller has permission to read EE credentials in this workspace
	userID := c.GetString("user_id")
	if userID == "" {
		return
	}

	var hasPermission bool

	err := deps.Storage.CallDatabaseFunction("has_permission", map[string]interface{}{
		"user_uuid":           userID,
		"required_permission": "external_endpoint:read-credentials",
		"workspace":           workspace,
	}, &hasPermission)
	if err != nil {
		klog.Warningf("Failed to check permission for credential backfill (user=%s, workspace=%s): %v", userID, workspace, err)
		return
	}

	if !hasPermission {
		return
	}

	ees, err := deps.Storage.ListExternalEndpoint(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(*req.Name)},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
		},
	})
	if err != nil || len(ees) == 0 {
		return
	}

	ee := &ees[0]
	if ee.Spec == nil {
		return
	}

	// Determine which URL to match against stored upstream entries:
	// prefer stored_upstream_url (original URL before edit), fall back to current request URL.
	matchURL := ""
	if req.StoredUpstreamURL != nil && *req.StoredUpstreamURL != "" {
		matchURL = *req.StoredUpstreamURL
	} else if req.Upstream != nil {
		matchURL = req.Upstream.URL
	}

	// An exact match wins, since stored entries may differ only by a trailing slash.
	fallback := ""

	for _, entry := range ee.Spec.Upstreams {
		if entry.Upstream == nil || entry.Auth == nil || entry.Auth.Credential == "" {
			continue
		}

		if matchURL == entry.Upstream.URL {
			req.Auth.Credential = entry.Auth.Credential
			return
		}

		if fallback == "" && strings.TrimRight(matchURL, "/") == strings.TrimRight(entry.Upstream.URL, "/") {
			fallback = entry.Auth.Credential
		}
	}

	req.Auth.Credential = fallback
}
