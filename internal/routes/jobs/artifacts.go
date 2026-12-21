// Package jobs serves the job routes that are not PostgREST tables.
package jobs

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	maxArtifactBytes    = 20 << 20
	maxJobArtifactBytes = 50 << 20
	maxJobArtifacts     = 32

	defaultArtifactContentType = "application/octet-stream"
)

var artifactNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

type Dependencies struct {
	Storage storage.Storage
	// JwtSecret is the key that artifact upload tokens are derived from.
	JwtSecret string
}

// RegisterJobArtifactRoutes registers job artifact routes
func RegisterJobArtifactRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	// Uploads come from the job itself with its upload token, not from a user,
	// so they skip the user auth middlewares.
	group.PUT("/jobs/:workspace/:name/artifacts/:file", handlePutJobArtifact(deps))

	readGroup := group.Group("/jobs/:workspace/:name/artifacts")
	readGroup.Use(middlewares...)
	// Reads go through the service role, so check workspace permissions first.
	readGroup.Use(middleware.RequireWorkspacePermission("job:read", middleware.PermissionDependencies{Storage: deps.Storage}))

	readGroup.GET("", handleListJobArtifacts(deps))
	readGroup.GET("/:file", handleGetJobArtifact(deps))
}

func handlePutJobArtifact(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		workspace, name, file := c.Param("workspace"), c.Param("name"), c.Param("file")

		token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "Bearer ")
		if !ok || token == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "missing job artifact token"})
			return
		}

		claims, err := auth.VerifyJobArtifactToken(deps.JwtSecret, token)
		if err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
			return
		}

		if claims.Workspace != workspace {
			c.JSON(http.StatusForbidden, gin.H{"error": "the token is not for this job"})
			return
		}

		if !validArtifactName(file) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid artifact name: use 1-128 of A-Z a-z 0-9 . _ - and no '..'"})
			return
		}

		job, status, err := getJob(deps, workspace, name)
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}

		if job.ID != claims.JobID {
			c.JSON(http.StatusForbidden, gin.H{"error": "the token is not for this job"})
			return
		}

		if jobEnded(job) {
			c.JSON(http.StatusConflict, gin.H{"error": "the job has ended or is being deleted; artifacts can only be uploaded while it runs"})
			return
		}

		if c.Request.ContentLength > maxArtifactBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": tooLargeMessage()})
			return
		}

		data, err := io.ReadAll(io.LimitReader(c.Request.Body, maxArtifactBytes+1))
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "failed to read the request body: " + err.Error()})
			return
		}

		if len(data) > maxArtifactBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": tooLargeMessage()})
			return
		}

		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])

		if want := c.GetHeader("Content-SHA256"); want != "" && !strings.EqualFold(strings.TrimSpace(want), digest) {
			c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("Content-SHA256 mismatch: the server got %s", digest)})
			return
		}

		contentType := c.GetHeader("Content-Type")
		if contentType == "" {
			contentType = defaultArtifactContentType
		}

		mediaType, _, _ := mime.ParseMediaType(contentType)

		var result string
		if err := deps.Storage.CallDatabaseFunction("put_job_artifact", map[string]interface{}{
			"p_job_id":          job.ID,
			"p_name":            file,
			"p_content_type":    contentType,
			"p_data":            base64.StdEncoding.EncodeToString(data),
			"p_sha256":          digest,
			"p_parse_json":      mediaType == "application/json",
			"p_max_files":       maxJobArtifacts,
			"p_max_total_bytes": maxJobArtifactBytes,
		}, &result); err != nil {
			klog.Errorf("Failed to store artifact %s of job %s/%s: %v", file, workspace, name, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store the artifact"})

			return
		}

		switch result {
		case "ok":
			c.JSON(http.StatusOK, v1.JobArtifact{Name: file, ContentType: contentType, Size: int64(len(data)), SHA256: digest})
		case "not_found":
			c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		case "conflict":
			c.JSON(http.StatusConflict, gin.H{"error": "the job has ended or is being deleted; artifacts can only be uploaded while it runs"})
		case "too_many_files":
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": fmt.Sprintf("a job can have at most %d artifacts", maxJobArtifacts)})
		case "quota_exceeded":
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": fmt.Sprintf("the artifacts of a job can total at most %d MiB", maxJobArtifactBytes>>20)})
		default:
			klog.Errorf("Unexpected put_job_artifact result %q for job %s/%s", result, workspace, name)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to store the artifact"})
		}
	}
}

func handleListJobArtifacts(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		job, status, err := getJob(deps, c.Param("workspace"), c.Param("name"))
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}

		artifacts := []v1.JobArtifact{}
		if err := deps.Storage.GenericQuery(storage.JOB_ARTIFACT_TABLE, "name,content_type,size,sha256,created_at,updated_at",
			[]storage.Filter{{Column: "job_id", Operator: "eq", Value: strconv.Itoa(job.ID)}}, &artifacts); err != nil {
			klog.Errorf("Failed to list artifacts of job %d: %v", job.ID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list artifacts"})

			return
		}

		sort.Slice(artifacts, func(i, j int) bool { return artifacts[i].Name < artifacts[j].Name })

		c.JSON(http.StatusOK, artifacts)
	}
}

type artifactContent struct {
	ContentType string `json:"content_type"`
	SHA256      string `json:"sha256"`
	// Data is bytea, which PostgREST returns as "\x" followed by hex.
	Data string `json:"data"`
}

func handleGetJobArtifact(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		file := c.Param("file")
		if !validArtifactName(file) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid artifact name"})
			return
		}

		job, status, err := getJob(deps, c.Param("workspace"), c.Param("name"))
		if err != nil {
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}

		var rows []artifactContent
		if err := deps.Storage.GenericQuery(storage.JOB_ARTIFACT_TABLE, "content_type,sha256,data", []storage.Filter{
			{Column: "job_id", Operator: "eq", Value: strconv.Itoa(job.ID)},
			{Column: "name", Operator: "eq", Value: file},
		}, &rows); err != nil {
			klog.Errorf("Failed to read artifact %s of job %d: %v", file, job.ID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read the artifact"})

			return
		}

		if len(rows) == 0 {
			c.JSON(http.StatusNotFound, gin.H{"error": "artifact not found"})
			return
		}

		data, err := hex.DecodeString(strings.TrimPrefix(rows[0].Data, `\x`))
		if err != nil {
			klog.Errorf("Failed to decode artifact %s of job %d: %v", file, job.ID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to read the artifact"})

			return
		}

		// The content comes from the job, so a browser must not render it in
		// the API's origin.
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%q", file))
		c.Header("X-Content-Type-Options", "nosniff")
		c.Header("Content-SHA256", rows[0].SHA256)
		c.Data(http.StatusOK, rows[0].ContentType, data)
	}
}

func validArtifactName(name string) bool {
	return artifactNamePattern.MatchString(name) && name != "." && !strings.Contains(name, "..")
}

func jobEnded(job *v1.Job) bool {
	if job.Metadata != nil && job.Metadata.DeletionTimestamp != "" {
		return true
	}

	return job.Status != nil && (job.Status.Phase.IsTerminal() || job.Status.Phase == v1.JobPhaseDELETED)
}

func tooLargeMessage() string {
	return fmt.Sprintf("an artifact can be at most %d MiB", maxArtifactBytes>>20)
}

// getJob also returns the HTTP status to answer with on error.
func getJob(deps *Dependencies, workspace, name string) (*v1.Job, int, error) {
	jobs, err := deps.Storage.ListJob(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(name)},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
		},
	})
	if err != nil {
		return nil, http.StatusInternalServerError, fmt.Errorf("failed to list jobs: %v", err)
	}

	if len(jobs) == 0 {
		return nil, http.StatusNotFound, fmt.Errorf("job not found")
	}

	return &jobs[0], http.StatusOK, nil
}
