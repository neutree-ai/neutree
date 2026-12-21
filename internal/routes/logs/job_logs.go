package logs

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/jobrunner"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// newJobRunner is replaced in tests. Reading logs does not use the
// accelerator manager, so none is passed.
var newJobRunner = func(cluster *v1.Cluster) (jobrunner.Runner, error) {
	return jobrunner.New(cluster, nil)
}

// RegisterJobLogsRoutes registers job logs routes
func RegisterJobLogsRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	jobGroup := group.Group("/jobs/:workspace/:name")
	jobGroup.Use(middlewares...)
	// The route reads from the cluster directly, so check workspace permissions first.
	jobGroup.Use(middleware.RequireWorkspacePermission("job:read", middleware.PermissionDependencies{Storage: deps.Storage}))

	jobGroup.GET("/logs", handleGetJobLogs(deps))
}

func handleGetJobLogs(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		workspace := c.Param("workspace")
		name := c.Param("name")

		var opts jobrunner.LogOptions

		if s := c.Query("tail_lines"); s != "" {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || n <= 0 {
				c.JSON(http.StatusBadRequest, gin.H{"error": "tail_lines must be a positive integer"})
				return
			}

			opts.TailLines = &n
		}

		job, cluster, status, err := getJobAndCluster(deps, workspace, name)
		if err != nil {
			klog.Errorf("Failed to get job %s/%s: %v", workspace, name, err)
			c.JSON(status, gin.H{"error": err.Error()})

			return
		}

		if job.Status.Phase == v1.JobPhasePENDING {
			c.JSON(http.StatusConflict, gin.H{"error": "job is pending; logs are not available yet"})
			return
		}

		runner, err := newJobRunner(cluster)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, jobrunner.ErrInvalidInput) {
				status = http.StatusBadRequest
			}

			c.JSON(status, gin.H{"error": err.Error()})

			return
		}

		stream, err := runner.Logs(c.Request.Context(), job, opts)
		if err != nil {
			klog.Errorf("Failed to read logs of job %s/%s: %v", workspace, name, err)

			switch {
			case errors.Is(err, jobrunner.ErrNotFound):
				c.JSON(http.StatusNotFound, gin.H{"error": "logs are no longer available: the job's runtime object is gone from the cluster"})
			case apierrors.IsBadRequest(err):
				// Kubernetes answers 400 while the container has not started yet.
				c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
			default:
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
			}

			return
		}
		defer stream.Close()

		setupStreamingResponse(c, false, "")

		if _, err := io.Copy(c.Writer, stream); err != nil {
			klog.Errorf("Failed to stream logs of job %s/%s: %v", workspace, name, err)
		}
	}
}

// getJobAndCluster also returns the HTTP status to answer with on error. The
// returned job always has a status with a runtime ref.
func getJobAndCluster(deps *Dependencies, workspace, name string) (*v1.Job, *v1.Cluster, int, error) {
	jobs, err := deps.Storage.ListJob(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(name)},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
		},
	})
	if err != nil {
		return nil, nil, http.StatusInternalServerError, fmt.Errorf("failed to list jobs: %v", err)
	}

	if len(jobs) == 0 {
		return nil, nil, http.StatusNotFound, fmt.Errorf("job not found")
	}

	job := &jobs[0]
	if job.Status == nil || job.Status.RuntimeRef == "" {
		return nil, nil, http.StatusConflict, fmt.Errorf("job has not been submitted to the cluster yet, so it has no logs")
	}

	clusters, err := deps.Storage.ListCluster(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(job.Spec.Cluster)},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
		},
	})
	if err != nil {
		return nil, nil, http.StatusInternalServerError, fmt.Errorf("failed to list clusters: %v", err)
	}

	if len(clusters) == 0 {
		return nil, nil, http.StatusNotFound, fmt.Errorf("cluster %s not found", job.Spec.Cluster)
	}

	return job, &clusters[0], http.StatusOK, nil
}
