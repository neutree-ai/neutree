package proxies

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"

	"github.com/gin-gonic/gin"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/jobrunner"
	"github.com/neutree-ai/neutree/pkg/callerlookup"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// validateJob checks job writes. metadata.name and metadata.workspace are
// validated by database triggers, as for every other resource.
//
// A PATCH that carries a spec replaces the whole composite column in
// PostgREST, so a partial spec would null every field it omits. It is
// therefore compared field by field against the stored spec and refused when
// anything but spec.cancel differs.
func validateJob(storageURL string, store storage.Storage) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost && c.Request.Method != http.MethodPatch {
			c.Next()
			return
		}

		body, validationErr := readJobBody(c)
		if validationErr != nil {
			rejectValidation(c, validationErr)
			return
		}

		if c.Request.Method == http.MethodPost {
			validationErr = validateJobCreate(store, body)
		} else {
			validationErr = validateJobPatch(c, storageURL, body)
		}

		if validationErr != nil {
			rejectValidation(c, validationErr)
			return
		}

		c.Next()
	}
}

func readJobBody(c *gin.Context) ([]byte, *validationError) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return nil, invalidJobPayloadError(err)
	}

	if err := c.Request.Body.Close(); err != nil {
		return nil, invalidJobPayloadError(err)
	}

	c.Request.Body = io.NopCloser(bytes.NewReader(body))
	c.Request.ContentLength = int64(len(body))
	c.Request.Header.Set("Content-Length", strconv.Itoa(len(body)))

	return body, nil
}

func validateJobCreate(store storage.Storage, body []byte) *validationError {
	var job v1.Job
	if err := json.Unmarshal(body, &job); err != nil {
		return invalidJobPayloadError(err)
	}

	if job.GetDeletionTimestamp() != "" {
		return nil
	}

	spec := job.Spec
	if spec == nil {
		return jobSpecError("spec is required")
	}

	if spec.Cluster == "" {
		return jobSpecError("spec.cluster is required")
	}

	if spec.Image == "" {
		return jobSpecError("spec.image is required")
	}

	if len(spec.Command) == 0 {
		return jobSpecError("spec.command must not be empty")
	}

	if err := jobrunner.ValidateSpec(spec); err != nil {
		return jobSpecError(err.Error())
	}

	if spec.TimeoutSeconds != nil && *spec.TimeoutSeconds <= 0 {
		return jobSpecError("spec.timeout_seconds must be greater than 0")
	}

	return validateJobClusterExists(store, &job)
}

func validateJobClusterExists(store storage.Storage, job *v1.Job) *validationError {
	if store == nil {
		return internalServerValidationError()
	}

	workspace := defaultWorkspace
	if job.GetWorkspace() != "" {
		workspace = job.GetWorkspace()
	}

	clusters, err := store.ListCluster(storage.ListOption{
		Filters: endpointClusterLookupFilters(job.Spec.Cluster, workspace),
	})
	if err != nil {
		return internalServerValidationError()
	}

	if len(clusters) == 0 {
		return jobClusterNotFoundError(fmt.Sprintf("cluster %s/%s not found", workspace, job.Spec.Cluster))
	}

	return nil
}

func validateJobPatch(c *gin.Context, storageURL string, body []byte) *validationError {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return invalidJobPayloadError(err)
	}

	// Without filters the PATCH would target every row the caller can see.
	if len(callerlookup.RowFilters(c.Request.URL.Query())) == 0 {
		return jobPatchTargetError("job lookup filters are required for job PATCH")
	}

	isSoftDelete, err := endpointPatchIsSoftDelete(raw)
	if err != nil {
		return invalidJobPayloadError(err)
	}

	// Soft delete leaves spec untouched (a database trigger enforces it), and
	// a patch without spec cannot change it.
	specRaw, hasSpec := raw["spec"]
	if isSoftDelete || !hasSpec {
		return nil
	}

	var patchSpec *v1.JobSpec
	if err := json.Unmarshal(specRaw, &patchSpec); err != nil {
		return invalidJobPayloadError(err)
	}

	current, validationErr := resolveJobPatch(c, storageURL)
	if validationErr != nil {
		return validationErr
	}

	oldSpec := current.Spec
	if oldSpec == nil {
		oldSpec = &v1.JobSpec{}
	}

	if patchSpec == nil {
		patchSpec = &v1.JobSpec{}
	}

	if field := jobImmutableFieldChanged(oldSpec, patchSpec); field != "" {
		return &validationError{
			Code:    "10343",
			Message: "job spec is immutable",
			Hint: fmt.Sprintf("spec.%s cannot be changed after creation; "+
				"send the complete spec and change only spec.cancel", field),
		}
	}

	if oldSpec.Cancel && !patchSpec.Cancel {
		return &validationError{
			Code:    "10345",
			Message: "job cancel cannot be revoked",
			Hint:    "spec.cancel can only change from false to true",
		}
	}

	return nil
}

// jobImmutableFieldChanged returns the first spec field other than cancel that
// differs, or "" when none does. Empty and absent optional values are equal.
func jobImmutableFieldChanged(oldSpec, newSpec *v1.JobSpec) string {
	switch {
	case oldSpec.Cluster != newSpec.Cluster:
		return "cluster"
	case oldSpec.Image != newSpec.Image:
		return "image"
	case !slices.Equal(oldSpec.Command, newSpec.Command):
		return "command"
	case !maps.Equal(oldSpec.Env, newSpec.Env):
		return "env"
	case !jobResourcesEqual(oldSpec.Resources, newSpec.Resources):
		return "resources"
	case !jobTimeoutEqual(oldSpec.TimeoutSeconds, newSpec.TimeoutSeconds):
		return "timeout_seconds"
	}

	return ""
}

func jobResourcesEqual(a, b *v1.ResourceSpec) bool {
	normalize := func(r *v1.ResourceSpec) v1.ResourceSpec {
		if r == nil {
			return v1.ResourceSpec{}
		}

		out := *r
		if len(out.Accelerator) == 0 {
			out.Accelerator = nil
		}

		return out
	}

	return reflect.DeepEqual(normalize(a), normalize(b))
}

func jobTimeoutEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}

	return *a == *b
}

// resolveJobPatch reads the PATCH target as the caller, so a row the caller
// cannot see is reported as not found.
func resolveJobPatch(c *gin.Context, storageURL string) (*v1.Job, *validationError) {
	job, validationErr := resolveSingleTarget[v1.Job](c, storageURL, storage.JOB_TABLE, "job", "*")
	if validationErr != nil {
		return nil, validationErr
	}

	if job == nil {
		return nil, jobPatchTargetError("job not found for job PATCH")
	}

	return job, nil
}

// countActiveJobs counts the jobs matching filters that have not finished and
// are not being deleted. A job without a status yet has not started either.
func countActiveJobs(s storage.Storage, filters []storage.Filter) (int, error) {
	jobs, err := s.ListJob(storage.ListOption{Filters: filters})
	if err != nil {
		return 0, err
	}

	count := 0

	for i := range jobs {
		if jobs[i].GetDeletionTimestamp() != "" {
			continue
		}

		if jobs[i].Status != nil && jobs[i].Status.Phase.IsTerminal() {
			continue
		}

		count++
	}

	return count, nil
}

func invalidJobPayloadError(err error) *validationError {
	return &validationError{Code: "10340", Message: "invalid job payload", Hint: err.Error()}
}

func jobSpecError(hint string) *validationError {
	return &validationError{Code: "10341", Message: "invalid job spec", Hint: hint}
}

func jobClusterNotFoundError(hint string) *validationError {
	return &validationError{Code: "10342", Message: "job target cluster not found", Hint: hint}
}

func jobPatchTargetError(hint string) *validationError {
	return &validationError{Code: "10344", Message: "invalid job patch target", Hint: hint}
}
