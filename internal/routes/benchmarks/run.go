// Package benchmarks serves the routes that the job of a benchmark reads.
package benchmarks

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/routes/datasets"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const contentType = "application/zstd"

type Dependencies struct {
	Storage storage.Storage
	// JwtSecret is the key that job tokens and gateway keys are derived from.
	JwtSecret string
}

// RunParameters is what the job needs to send the requests.
type RunParameters struct {
	BaseURL             string              `json:"base_url"`
	APIKey              string              `json:"api_key"`
	Model               string              `json:"model"`
	Levels              []v1.BenchmarkLevel `json:"levels"`
	LevelTimeoutSeconds int                 `json:"level_timeout_seconds"`
	ContentSHA256       string              `json:"content_sha256"`
	// MaxModelLen is a fallback for endpoints whose /v1/models does not report
	// it, such as those behind the router of a Kubernetes cluster.
	MaxModelLen int `json:"max_model_len,omitempty"`
}

// RegisterBenchmarkJobRoutes registers the routes for the job of a benchmark
func RegisterBenchmarkJobRoutes(group *gin.RouterGroup, _ []gin.HandlerFunc, deps *Dependencies) {
	// The caller is a job with its artifact token, not a user, so the user auth
	// middlewares do not apply.
	group.GET("/benchmarks/:workspace/:name/run", handleRun(deps))
	group.GET("/benchmarks/:workspace/:name/content", handleContent(deps))
}

func handleRun(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")

		benchmark, status, err := authorizeJob(c, deps)
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}

		endpoints, err := deps.Storage.ListEndpoint(byWorkspaceName(benchmark.Metadata.Workspace, benchmark.Spec.Endpoint))
		if err != nil {
			klog.Errorf("Failed to get the endpoint of benchmark %s: %v", benchmark.Metadata.WorkspaceName(), err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get the endpoint"})

			return
		}

		if len(endpoints) == 0 || endpoints[0].Status == nil || endpoints[0].Status.ServiceURL == "" {
			c.JSON(http.StatusConflict, gin.H{"error": "the endpoint has no address; retry"})
			return
		}

		key, err := auth.BenchmarkGatewayKey(deps.JwtSecret, benchmark.ID, benchmark.Status.JobID)
		if err != nil {
			klog.Errorf("Failed to derive the key of benchmark %s: %v", benchmark.Metadata.WorkspaceName(), err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to derive the key"})

			return
		}

		params := RunParameters{
			BaseURL:       endpoints[0].Status.ServiceURL,
			APIKey:        key,
			Model:         benchmark.Status.Target.ServedModel,
			Levels:        benchmark.Spec.Levels,
			ContentSHA256: benchmark.Status.Dataset.ContentSHA256,
			MaxModelLen:   configuredMaxModelLen(benchmark.Status.Target.EngineArgs),
		}
		if benchmark.Spec.LevelTimeoutSeconds != nil {
			params.LevelTimeoutSeconds = *benchmark.Spec.LevelTimeoutSeconds
		}

		c.JSON(http.StatusOK, params)
	}
}

// configuredMaxModelLen returns 0 unless the engine args set max_model_len to a
// positive integer.
func configuredMaxModelLen(engineArgs any) int {
	args, _ := engineArgs.(map[string]any)

	length, ok := args["max_model_len"].(float64)
	if !ok || length < 1 || length != math.Trunc(length) {
		return 0
	}

	return int(length)
}

func handleContent(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		benchmark, status, err := authorizeJob(c, deps)
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}

		snapshot := benchmark.Status.Dataset
		gone := gin.H{"error": "the dataset was deleted or replaced after the benchmark started"}

		// By ID: the name may belong to a newer dataset by now.
		ds, err := deps.Storage.GetDataset(strconv.Itoa(snapshot.ID))
		if errors.Is(err, storage.ErrResourceNotFound) {
			c.JSON(http.StatusGone, gone)
			return
		}

		var data []byte

		if err == nil {
			if ds.GetDeletionTimestamp() != "" || ds.Spec == nil {
				c.JSON(http.StatusGone, gone)
				return
			}

			data, err = readContent(deps.Storage, ds)
		}

		if err != nil {
			klog.Errorf("Failed to read the dataset of benchmark %s: %v", benchmark.Metadata.WorkspaceName(), err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read the dataset"})

			return
		}

		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != snapshot.ContentSHA256 {
			c.JSON(http.StatusGone, gone)
			return
		}

		c.Data(http.StatusOK, contentType, data)
	}
}

func readContent(s storage.Storage, ds *v1.Dataset) ([]byte, error) {
	f, err := datasets.OpenContent(s, ds)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	return io.ReadAll(f)
}

// authorizeJob returns the benchmark that the calling job runs. The token
// proves which job the caller is; status.job_id, which users cannot write,
// says whether that job runs this benchmark.
func authorizeJob(c *gin.Context, deps *Dependencies) (*v1.Benchmark, int, error) {
	claims, err := auth.JobFromRequest(c.Request, deps.JwtSecret)
	if err != nil {
		return nil, http.StatusUnauthorized, err
	}

	workspace, name := c.Param("workspace"), c.Param("name")
	forbidden := errors.New("the token is not for the job that runs this benchmark")

	if claims.Workspace != workspace {
		return nil, http.StatusForbidden, forbidden
	}

	benchmarks, err := deps.Storage.ListBenchmark(byWorkspaceName(workspace, name))
	if err != nil {
		klog.Errorf("Failed to get benchmark %s/%s: %v", workspace, name, err)
		return nil, http.StatusInternalServerError, errors.New("failed to get the benchmark")
	}

	// 403, not 404: any job token could otherwise probe for benchmark names.
	if len(benchmarks) == 0 {
		return nil, http.StatusForbidden, forbidden
	}

	benchmark := &benchmarks[0]
	if benchmark.GetDeletionTimestamp() != "" || benchmark.Spec == nil || benchmark.Spec.Cancel {
		return nil, http.StatusForbidden, forbidden
	}

	status := v1.BenchmarkStatus{}
	if benchmark.Status != nil {
		status = *benchmark.Status
	}

	switch code := claims.OwnerJobStatus(status.JobID, status.Phase == v1.BenchmarkPhaseRUNNING,
		status.Phase.IsTerminal() || status.Phase == v1.BenchmarkPhaseDELETED); code {
	case http.StatusOK:
	case http.StatusConflict:
		return nil, code, errors.New("the benchmark has no job yet; retry")
	default:
		return nil, code, forbidden
	}

	// The controller writes the snapshots together with the job ID.
	if status.Target == nil || status.Dataset == nil {
		return nil, http.StatusInternalServerError, errors.New("the benchmark has no snapshot of its inputs")
	}

	return benchmark, http.StatusOK, nil
}

func byWorkspaceName(workspace, name string) storage.ListOption {
	return storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(name)},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
		},
	}
}
