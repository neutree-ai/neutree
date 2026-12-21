package logs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const k8sLogType = "logs"

type Dependencies struct {
	Storage         storage.Storage
	HTTPClient      util.HTTPClient
	K8sClient       util.K8sClient
	AITraceStoreURL string
	// JwtSecret is the key that job tokens are derived from.
	JwtSecret string
}

// LogSourcesResponse represents the response for log sources discovery
type LogSourcesResponse struct {
	Deployments []DeploymentInfo `json:"deployments"`
}

// DeploymentInfo represents deployment information
type DeploymentInfo struct {
	Name     string        `json:"name"`
	Replicas []ReplicaInfo `json:"replicas"`
}

// ReplicaInfo represents replica information.
//
// Failed marks a synthesized replica recovered from the Ray state API
// after Ray Serve removed the actor from the live applications response;
// only stderr / stdout log types are available in that case (no
// log_file_path means the application log file cannot be addressed).
type ReplicaInfo struct {
	ReplicaID string    `json:"replica_id"`
	Failed    bool      `json:"failed,omitempty"`
	Logs      []LogInfo `json:"logs"`
}

// LogInfo represents log information
type LogInfo struct {
	Type          string `json:"type"` // "application" | "stderr" | "stdout" | "logs"
	URL           string `json:"url"`
	DownloadURL   string `json:"download_url"`
	ContainerName string `json:"container_name,omitempty"`
	RestartCount  int32  `json:"restart_count,omitempty"`
	Started       bool   `json:"started,omitempty"`
}

// RayApplicationsResponse represents Ray Dashboard API response structure.
//
// TODO: Ray dashboard API types and calls belong in `internal/ray/dashboard/`,
// not in the routes layer. These types (RayApplicationsResponse,
// RayApplication, RayDeployment, RayReplica) and the inline
// `httpClient.Get("/api/serve/applications/")` calls in getRayLogSources
// and streamRayLogs should be replaced with a typed
// `dashboard.GetServeApplicationsForLogs` (or equivalent) so callers go
// through `dashboard.Client.doRequest` instead of hand-rolled HTTP.
type RayApplicationsResponse struct {
	Applications map[string]RayApplication `json:"applications"`
}

// RayApplication represents a Ray application
type RayApplication struct {
	Name        string                   `json:"name"`
	Deployments map[string]RayDeployment `json:"deployments"`
}

// RayDeployment represents a Ray deployment
type RayDeployment struct {
	Replicas []RayReplica `json:"replicas"`
}

// RayReplica represents a Ray replica
type RayReplica struct {
	NodeID      string `json:"node_id"`
	ActorID     string `json:"actor_id"`
	LogFilePath string `json:"log_file_path"`
	ReplicaID   string `json:"replica_id"`
}

// setupStreamingResponse configures response headers for streaming logs
func setupStreamingResponse(c *gin.Context, download bool, filename string) {
	// Set chunked transfer encoding for consistent streaming behavior
	c.Header("Content-Type", "text/plain; charset=utf-8")
	c.Header("Transfer-Encoding", "chunked")
	c.Header("X-Content-Type-Options", "nosniff")

	if download {
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))
	}

	c.Status(http.StatusOK)
}

// RegisterEndpointLogsRoutes registers endpoint logs routes
func RegisterEndpointLogsRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	logsGroup := group.Group("/endpoints/:workspace/:name")
	logsGroup.Use(middlewares...)
	// Log routes access cluster APIs directly, so check workspace permissions before accessing logs.
	logsGroup.Use(middleware.RequireWorkspacePermission("endpoint:read", middleware.PermissionDependencies{Storage: deps.Storage}))

	// Log sources discovery
	logsGroup.GET("/log-sources", handleGetLogSources(deps))

	// Log content retrieval - support both GET and HEAD for download compatibility
	logHandler := handleGetLogs(deps)
	logsGroup.GET("/logs/:replica_id/:log_type", logHandler)
	logsGroup.HEAD("/logs/:replica_id/:log_type", logHandler)
}

// handleGetLogSources handles the log sources discovery request
func handleGetLogSources(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		workspace := c.Param("workspace")
		name := c.Param("name")

		if workspace == "" || name == "" {
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "workspace and name are required",
			})

			return
		}

		// Get endpoint
		endpoint, cluster, err := getEndpointAndCluster(deps, workspace, name)
		if err != nil {
			klog.Errorf("Failed to get endpoint and cluster: %v", err)
			c.JSON(http.StatusNotFound, gin.H{
				"error": err.Error(),
			})

			return
		}

		// Route based on cluster type
		var response *LogSourcesResponse

		switch cluster.Spec.Type {
		case v1.SSHClusterType:
			response, err = getRayLogSources(cluster, deps.HTTPClient, workspace, name)
		case v1.KubernetesClusterType:
			response, err = getK8sLogSources(cluster, endpoint, workspace, name)
		default:
			c.JSON(http.StatusBadRequest, gin.H{
				"error": fmt.Sprintf("unsupported cluster type: %s", cluster.Spec.Type),
			})

			return
		}

		if err != nil {
			klog.Errorf("Failed to get log sources: %v", err)
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": fmt.Sprintf("failed to get log sources: %v", err),
			})

			return
		}

		c.JSON(http.StatusOK, response)
	}
}

// handleGetLogs handles the log content retrieval request with streaming
func handleGetLogs(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		workspace := c.Param("workspace")
		name := c.Param("name")
		replicaID := c.Param("replica_id")
		logType := c.Param("log_type")

		if workspace == "" || name == "" || replicaID == "" || logType == "" {
			c.JSON(http.StatusBadRequest, gin.H{
				"error": "workspace, name, replica_id, and log_type are required",
			})

			return
		}

		// Parse query parameters
		linesStr := c.DefaultQuery("lines", "1000")

		lines, err := strconv.ParseInt(linesStr, 10, 64)
		if err != nil || lines <= 0 {
			lines = 1000
		}

		download := c.DefaultQuery("download", "false") == "true"

		// Get endpoint and cluster
		endpoint, cluster, err := getEndpointAndCluster(deps, workspace, name)
		if err != nil {
			klog.Errorf("Failed to get endpoint and cluster: %v", err)
			c.JSON(http.StatusNotFound, gin.H{
				"error": err.Error(),
			})

			return
		}

		var options *corev1.PodLogOptions
		var filenameSuffix string

		switch cluster.Spec.Type {
		case v1.SSHClusterType:
			filenameSuffix = logType
		case v1.KubernetesClusterType:
			options, err = prepareK8sLogOptions(c, cluster, deps.K8sClient, endpoint, replicaID, logType, lines)
			if err != nil {
				klog.Errorf("Failed to prepare Kubernetes logs: %v", err)

				status := http.StatusInternalServerError
				if apierrors.IsBadRequest(err) {
					status = http.StatusBadRequest
				} else if apierrors.IsNotFound(err) {
					status = http.StatusNotFound
				}

				c.JSON(status, gin.H{"error": err.Error()})

				return
			}

			filenameSuffix = options.Container + "-current"
			if options.Previous {
				filenameSuffix = options.Container + "-previous"
			}
		default:
			c.JSON(http.StatusBadRequest, gin.H{
				"error": fmt.Sprintf("unsupported cluster type: %s", cluster.Spec.Type),
			})

			return
		}

		filename := fmt.Sprintf("%s-%s-%s-%s.log", workspace, name, replicaID, filenameSuffix)
		setupStreamingResponse(c, download, filename)

		// For HEAD requests, only return headers without body
		if c.Request.Method == http.MethodHead {
			return
		}

		// Route based on cluster type and stream logs directly
		var streamErr error

		switch cluster.Spec.Type {
		case v1.SSHClusterType:
			streamErr = streamRayLogs(c, cluster, deps.HTTPClient, workspace, name, replicaID, logType, lines)
		case v1.KubernetesClusterType:
			streamErr = streamK8sLogs(c, cluster, deps.K8sClient, replicaID, options)
		default:
			c.JSON(http.StatusBadRequest, gin.H{
				"error": fmt.Sprintf("unsupported cluster type: %s", cluster.Spec.Type),
			})

			return
		}

		if streamErr != nil {
			klog.Errorf("Failed to stream logs: %v", streamErr)

			// Gin stages streaming headers until the first write, so acquisition errors can still return JSON.
			if !c.Writer.Written() {
				headers := c.Writer.Header()
				headers.Del("Content-Type")
				headers.Del("Content-Disposition")
				headers.Del("Transfer-Encoding")

				status := http.StatusInternalServerError
				if apierrors.IsBadRequest(streamErr) {
					status = http.StatusBadRequest
				} else if apierrors.IsNotFound(streamErr) {
					status = http.StatusNotFound
				}

				c.JSON(status, gin.H{"error": streamErr.Error()})
			}
		}
	}
}

// getEndpointAndCluster retrieves the endpoint and its cluster
func getEndpointAndCluster(deps *Dependencies, workspace, name string) (*v1.Endpoint, *v1.Cluster, error) {
	// Get endpoint
	endpoints, err := deps.Storage.ListEndpoint(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->name",
				Operator: "eq",
				Value:    strconv.Quote(name),
			},
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(workspace),
			},
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list endpoints: %v", err)
	}

	if len(endpoints) == 0 {
		return nil, nil, fmt.Errorf("endpoint not found")
	}

	endpoint := &endpoints[0]

	// Get cluster
	clusters, err := deps.Storage.ListCluster(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->name",
				Operator: "eq",
				Value:    strconv.Quote(endpoint.Spec.Cluster),
			},
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(endpoint.Metadata.Workspace),
			},
		},
	})

	if err != nil {
		return nil, nil, fmt.Errorf("failed to list clusters: %v", err)
	}

	if len(clusters) == 0 {
		return nil, nil, fmt.Errorf("cluster not found")
	}

	return endpoint, &clusters[0], nil
}

// getRayLogSources gets log sources from Ray Dashboard API
func getRayLogSources(cluster *v1.Cluster, httpClient util.HTTPClient, workspace, endpointName string) (*LogSourcesResponse, error) {
	dashboardURL := cluster.Status.DashboardURL
	if dashboardURL == "" {
		return nil, fmt.Errorf("dashboard_url not found in cluster")
	}

	// Call Ray Dashboard API to get applications
	url := fmt.Sprintf("%s/api/serve/applications/", dashboardURL)

	resp, err := httpClient.Get(url)
	if err != nil {
		return nil, fmt.Errorf("failed to call Ray Dashboard API: %v", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Ray Dashboard API returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %v", err)
	}

	var rayApps RayApplicationsResponse
	if err := json.Unmarshal(body, &rayApps); err != nil {
		return nil, fmt.Errorf("failed to parse Ray applications response: %v", err)
	}

	// Find the application for this endpoint
	appName := fmt.Sprintf("%s_%s", workspace, endpointName)
	app, ok := rayApps.Applications[appName]

	if !ok {
		return nil, fmt.Errorf("application %s not found in Ray Dashboard", appName)
	}

	// Build response
	response := &LogSourcesResponse{
		Deployments: []DeploymentInfo{},
	}

	for deploymentName, deployment := range app.Deployments {
		replicas := []ReplicaInfo{}

		for _, replica := range deployment.Replicas {
			logs := []LogInfo{
				{
					Type:        "application",
					URL:         fmt.Sprintf("/api/v1/endpoints/%s/%s/logs/%s/application", workspace, endpointName, replica.ReplicaID),
					DownloadURL: fmt.Sprintf("/api/v1/endpoints/%s/%s/logs/%s/application?download=true", workspace, endpointName, replica.ReplicaID),
				},
				{
					Type:        "stderr",
					URL:         fmt.Sprintf("/api/v1/endpoints/%s/%s/logs/%s/stderr", workspace, endpointName, replica.ReplicaID),
					DownloadURL: fmt.Sprintf("/api/v1/endpoints/%s/%s/logs/%s/stderr?download=true", workspace, endpointName, replica.ReplicaID),
				},
				{
					Type:        "stdout",
					URL:         fmt.Sprintf("/api/v1/endpoints/%s/%s/logs/%s/stdout", workspace, endpointName, replica.ReplicaID),
					DownloadURL: fmt.Sprintf("/api/v1/endpoints/%s/%s/logs/%s/stdout?download=true", workspace, endpointName, replica.ReplicaID),
				},
			}
			replicas = append(replicas, ReplicaInfo{
				ReplicaID: replica.ReplicaID,
				Logs:      logs,
			})
		}

		if len(replicas) == 0 {
			// State-API fallback failure is non-fatal here: log-sources should
			// still return whatever live deployments exist with empty replicas.
			// streamRayLogs takes the opposite stance and propagates the error,
			// because a failing log stream cannot return partial output.
			failed, err := dashboard.FindFailedActorForDeployment(dashboard.NewDashboardService(dashboardURL), appName, deploymentName)
			if err != nil {
				klog.Warningf("failed to look up DEAD actors for %s/%s: %v", appName, deploymentName, err)
			} else if failed != nil {
				replicas = append(replicas, buildFailedReplicaInfo(workspace, endpointName, dashboard.ReplicaShortIDFromActor(failed)))
			}
		}

		response.Deployments = append(response.Deployments, DeploymentInfo{
			Name:     deploymentName,
			Replicas: replicas,
		})
	}

	return response, nil
}

// buildFailedReplicaInfo synthesizes a ReplicaInfo for a DEAD actor
// recovered from the state API. Only stderr / stdout log types are
// exposed because the application log file path is not retained in
// the actor table once Ray Serve has removed the replica.
func buildFailedReplicaInfo(workspace, endpointName, replicaID string) ReplicaInfo {
	mkLog := func(t string) LogInfo {
		return LogInfo{
			Type:        t,
			URL:         fmt.Sprintf("/api/v1/endpoints/%s/%s/logs/%s/%s", workspace, endpointName, replicaID, t),
			DownloadURL: fmt.Sprintf("/api/v1/endpoints/%s/%s/logs/%s/%s?download=true", workspace, endpointName, replicaID, t),
		}
	}

	return ReplicaInfo{
		ReplicaID: replicaID,
		Failed:    true,
		Logs:      []LogInfo{mkLog("stderr"), mkLog("stdout")},
	}
}

// getK8sLogSources gets log sources from Kubernetes cluster
func getK8sLogSources(cluster *v1.Cluster, endpoint *v1.Endpoint, workspace, endpointName string) (*LogSourcesResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Get pods for this endpoint
	logInfos, err := util.GetEndpointLogsInfo(ctx, cluster, endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to get endpoint logs info: %v", err)
	}

	if len(logInfos) == 0 {
		return nil, fmt.Errorf("no pods found for endpoint %s", endpointName)
	}

	// Build response
	replicas := []ReplicaInfo{}

	for _, info := range logInfos {
		baseURL := fmt.Sprintf("/api/v1/endpoints/%s/%s/logs/%s/logs", workspace, endpointName, info.ReplicaID)
		logs := make([]LogInfo, 0, len(info.Containers))

		for _, container := range info.Containers {
			logURL := fmt.Sprintf("%s?container=%s", baseURL, url.QueryEscape(container.Name))
			logs = append(logs, LogInfo{
				Type:          k8sLogType,
				URL:           logURL,
				DownloadURL:   logURL + "&download=true",
				ContainerName: container.Name,
				RestartCount:  container.RestartCount,
				Started:       container.Started,
			})
		}

		replicas = append(replicas, ReplicaInfo{
			ReplicaID: info.ReplicaID,
			Logs:      logs,
		})
	}

	response := &LogSourcesResponse{
		Deployments: []DeploymentInfo{
			{
				Name:     "Backend",
				Replicas: replicas,
			},
		},
	}

	return response, nil
}

// streamRayLogs streams logs from Ray Dashboard API directly to the response
func streamRayLogs(c *gin.Context, cluster *v1.Cluster, httpClient util.HTTPClient, workspace, endpointName, replicaID, logType string, lines int64) error {
	dashboardURL := cluster.Status.DashboardURL
	if dashboardURL == "" {
		return fmt.Errorf("dashboard_url not found in cluster")
	}

	// First, get the application info to find node_id, actor_id, and log_file_path
	appURL := fmt.Sprintf("%s/api/serve/applications/", dashboardURL)

	resp, err := httpClient.Get(appURL)
	if err != nil {
		return fmt.Errorf("failed to call Ray Dashboard API: %v", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Ray Dashboard API returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %v", err)
	}

	var rayApps RayApplicationsResponse
	if err := json.Unmarshal(body, &rayApps); err != nil {
		return fmt.Errorf("failed to parse Ray applications response: %v", err)
	}

	// Find the replica
	appName := fmt.Sprintf("%s_%s", workspace, endpointName)
	app, ok := rayApps.Applications[appName]

	if !ok {
		return fmt.Errorf("application %s not found", appName)
	}

	var replica *RayReplica

	for _, deployment := range app.Deployments {
		for _, r := range deployment.Replicas {
			if r.ReplicaID == replicaID {
				replica = &r
				break
			}
		}

		if replica != nil {
			break
		}
	}

	// Build log URL based on log type. When the replica is not in the
	// live applications response (Ray Serve removed the failed actor),
	// fall back to the state API to recover the actor_id.
	var logURL string

	if replica != nil {
		switch logType {
		case "application":
			// Remove leading slash from log file path if present
			logFilePath := replica.LogFilePath
			if len(logFilePath) > 0 && logFilePath[0] == '/' {
				logFilePath = logFilePath[1:]
			}

			logURL = fmt.Sprintf("%s/api/v0/logs/file?node_id=%s&filename=%s&lines=%d&format=text",
				dashboardURL, replica.NodeID, logFilePath, lines)
		case "stderr":
			logURL = fmt.Sprintf("%s/api/v0/logs/file?actor_id=%s&suffix=err&lines=%d&format=text",
				dashboardURL, replica.ActorID, lines)
		case "stdout":
			logURL = fmt.Sprintf("%s/api/v0/logs/file?actor_id=%s&suffix=out&lines=%d&format=text",
				dashboardURL, replica.ActorID, lines)
		default:
			return fmt.Errorf("unsupported log type: %s", logType)
		}
	} else {
		deploymentNames := make([]string, 0, len(app.Deployments))
		for n := range app.Deployments {
			deploymentNames = append(deploymentNames, n)
		}

		failedActor, err := dashboard.LookupFailedActorAcrossDeployments(
			dashboard.NewDashboardService(dashboardURL), appName, deploymentNames, replicaID,
		)
		if err != nil {
			return err
		}

		if failedActor == nil {
			return fmt.Errorf("replica %s not found", replicaID)
		}

		switch logType {
		case "stderr":
			logURL = fmt.Sprintf("%s/api/v0/logs/file?actor_id=%s&suffix=err&lines=%d&format=text",
				dashboardURL, failedActor.ActorID, lines)
		case "stdout":
			logURL = fmt.Sprintf("%s/api/v0/logs/file?actor_id=%s&suffix=out&lines=%d&format=text",
				dashboardURL, failedActor.ActorID, lines)
		case "application":
			return fmt.Errorf("application log is unavailable for failed replica %s; use stderr or stdout", replicaID)
		default:
			return fmt.Errorf("unsupported log type: %s", logType)
		}
	}

	// Fetch logs
	logResp, err := httpClient.Get(logURL)
	if err != nil {
		return fmt.Errorf("failed to fetch logs: %v", err)
	}
	defer logResp.Body.Close()

	if logResp.StatusCode != http.StatusOK {
		return fmt.Errorf("Ray logs API returned status %d", logResp.StatusCode)
	}

	// Stream logs directly to response without buffering in memory
	_, err = io.Copy(c.Writer, logResp.Body)
	if err != nil {
		return fmt.Errorf("failed to stream logs: %v", err)
	}

	return nil
}

// streamK8sLogs streams current or previous logs from a regular or init container.
func streamK8sLogs(c *gin.Context, cluster *v1.Cluster, k8sClient util.K8sClient,
	replicaID string, options *corev1.PodLogOptions,
) error {
	ctx := c.Request.Context()

	stream, err := k8sClient.GetPodLogs(ctx, cluster, util.ClusterNamespace(cluster), replicaID, options)
	if err != nil {
		return fmt.Errorf("failed to stream logs: %w", err)
	}
	defer stream.Close()

	_, err = io.Copy(c.Writer, stream)
	if err != nil {
		return fmt.Errorf("failed to copy logs: %v", err)
	}

	return nil
}

func prepareK8sLogOptions(c *gin.Context, cluster *v1.Cluster, k8sClient util.K8sClient, endpoint *v1.Endpoint,
	replicaID, logType string, lines int64,
) (*corev1.PodLogOptions, error) {
	if logType != k8sLogType {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("unsupported log type for Kubernetes: %s (only 'logs' is supported)", logType))
	}

	previous, err := strconv.ParseBool(c.DefaultQuery("previous", "false"))
	if err != nil {
		return nil, apierrors.NewBadRequest(fmt.Sprintf("previous must be a boolean: %v", err))
	}

	pod, err := k8sClient.GetPod(c.Request.Context(), cluster, util.ClusterNamespace(cluster), replicaID)
	if err != nil {
		return nil, fmt.Errorf("failed to get pod %s: %w", replicaID, err)
	}

	// A caller can supply any replica ID; restrict it to this endpoint's inference pods.
	if pod.Labels["workspace"] != endpoint.Metadata.Workspace || pod.Labels["endpoint"] != endpoint.Metadata.Name || pod.Labels["app"] != "inference" {
		return nil, apierrors.NewBadRequest("pod does not belong to this endpoint")
	}

	containerName := c.Query("container")
	if containerName == "" {
		if len(pod.Spec.Containers) == 0 {
			return nil, apierrors.NewBadRequest(fmt.Sprintf("no containers found in pod %s", replicaID))
		}

		containerName = pod.Spec.Containers[0].Name
	}

	for _, container := range util.GetPodLogContainers(pod) {
		if container.Name == containerName {
			options := &corev1.PodLogOptions{Container: containerName, Previous: previous, Timestamps: true}
			if lines > 0 {
				options.TailLines = &lines
			}

			return options, nil
		}
	}

	return nil, apierrors.NewBadRequest("container does not belong to the selected pod")
}
