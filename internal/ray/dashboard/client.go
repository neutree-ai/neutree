package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

type DashboardService interface {
	GetClusterMetadata() (*ClusterMetadataResponse, error)
	ListNodes() ([]v1.NodeSummary, error)
	GetClusterStatus() (v1.RayAPIClusterStatus, error)

	// Serve related methods
	GetServeApplications() (*RayServeApplicationsResponse, error)
	UpdateServeApplications(appsReq RayServeApplicationsRequest) error
	GetActorLog(actorID, suffix string, lines int) (string, error)
	GetActorLogHead(ctx context.Context, actorID, suffix string, maxBytes int64) (string, error)

	// State API: actor listing with filters
	ListActors(filters []ActorFilter, detail bool, limit int) (*ActorsResponse, error)

	// Jobs API
	SubmitJob(req JobSubmitRequest) error
	GetJob(submissionID string) (*JobDetails, error)
	StopJob(submissionID string) error
	DeleteJob(submissionID string) error
	GetJobLogs(ctx context.Context, submissionID string) (string, error)
}

type Client struct {
	dashboardURL string
	client       *http.Client
}

type NewDashboardServiceFunc func(dashboardURL string) DashboardService

var (
	NewDashboardService NewDashboardServiceFunc = new
)

func new(dashboardURL string) DashboardService {
	return &Client{
		dashboardURL: dashboardURL,
		client: &http.Client{
			Timeout: time.Second * 30,
		},
	}
}

func (c *Client) doRequest(method, path string, body, result interface{}) error {
	return c.doRequestContext(context.Background(), method, path, body, result)
}

func (c *Client) doRequestContext(ctx context.Context, method, path string, body, result interface{}) error {
	var reqBody io.Reader

	if body != nil {
		jsonData, err := json.Marshal(body)
		if err != nil {
			return err
		}

		reqBody = bytes.NewBuffer(jsonData)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.dashboardURL+path, reqBody)
	if err != nil {
		return err
	}

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// The body carries the Python error, which is the only way to tell
		// "already exists" from other 500s.
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

		return &RequestError{StatusCode: resp.StatusCode, Status: resp.Status, Body: string(errBody)}
	}

	if result != nil {
		return json.NewDecoder(resp.Body).Decode(result)
	}

	return nil
}

// RequestError is a non-200 response from the dashboard.
type RequestError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *RequestError) Error() string {
	return fmt.Sprintf("API request failed: %s", e.Status)
}

type ClusterMetadataResponse struct {
	Result  bool                      `json:"result"`
	Message string                    `json:"message"`
	Data    v1.RayClusterMetadataData `json:"data"`
}

func (c *Client) GetClusterMetadata() (*ClusterMetadataResponse, error) {
	var result ClusterMetadataResponse
	err := c.doRequest("GET", "/api/v0/cluster_metadata", nil, &result)

	return &result, err
}

type NodeListResponse struct {
	Data NodeListData `json:"data"`
}

type NodeListData struct {
	Summary []v1.NodeSummary `json:"summary"`
}

func (c *Client) ListNodes() ([]v1.NodeSummary, error) {
	var result NodeListResponse
	err := c.doRequest("GET", "/nodes?view=summary", nil, &result)

	return result.Data.Summary, err
}

type ClusterStatusResponse struct {
	Result bool              `json:"result"`
	Msg    string            `json:"msg"`
	Data   ClusterStatusData `json:"data"`
}

type ClusterStatusData struct {
	AutoscalingStatus string                 `json:"autoscalingStatus"`
	ClusterStatus     v1.RayAPIClusterStatus `json:"clusterStatus"`
}

func (c *Client) GetClusterStatus() (v1.RayAPIClusterStatus, error) {
	var result ClusterStatusResponse
	err := c.doRequest("GET", "/api/cluster_status?format=0", nil, &result)

	return result.Data.ClusterStatus, err
}
