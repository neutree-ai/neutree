// Package jobrunner runs a Job on the cluster it targets and reports what the
// cluster observed. It is stateless: everything it needs is in the Job record.
package jobrunner

import (
	"context"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"

	"github.com/distribution/reference"
	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
)

var (
	// ErrInvalidInput marks a failure that retrying cannot fix.
	ErrInvalidInput = errors.New("invalid job input")
	// ErrNotFound means the object on the cluster does not exist.
	ErrNotFound = errors.New("job runtime object not found")
	// ErrStopping means a stop was requested but the cluster has not confirmed
	// that the job ended. The caller keeps the phase and retries.
	ErrStopping = errors.New("job is still stopping")
	// ErrLogsNotReady means the job's container has not started, so it has no
	// logs yet.
	ErrLogsNotReady = errors.New("job logs are not ready")
)

// Status is what the cluster observed. Phase is never Cancelled or Deleted;
// those come from the controller.
type Status struct {
	Phase          v1.JobPhase
	Reason         string
	ErrorMessage   string
	StartTime      string
	CompletionTime string
	ExitCode       *int
	// DeadlineExceeded asks the caller to stop a job that still runs past its
	// timeout; ErrorMessage then says so. Kubernetes enforces the timeout itself.
	DeadlineExceeded bool
}

// LogOptions selects the part of the job output to read.
type LogOptions struct {
	// TailLines limits the output to the last N lines; nil reads it all.
	TailLines *int64
}

type Runner interface {
	// Submit creates the runtime object and returns its name. It is idempotent.
	// env is set in the job container on top of the job's own env.
	Submit(ctx context.Context, job *v1.Job, env map[string]string) (runtimeRef string, err error)
	// GetStatus returns ErrNotFound if the runtime object is gone.
	GetStatus(ctx context.Context, job *v1.Job) (*Status, error)
	// Stop kills a running job. A missing object is not an error. It returns
	// ErrStopping until the job is confirmed gone.
	Stop(ctx context.Context, job *v1.Job) error
	// Cleanup removes the runtime object. A missing object is not an error.
	Cleanup(ctx context.Context, job *v1.Job) error
	// Logs returns the job's output. It returns ErrNotFound if the cluster no
	// longer has it, and ErrLogsNotReady if there is none yet.
	Logs(ctx context.Context, job *v1.Job, opts LogOptions) (io.ReadCloser, error)
}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidateSpec checks image and env names by the same rules on every kind of
// cluster. The API calls it to report problems at creation, and Submit calls it
// because the stored spec is what runs.
func ValidateSpec(spec *v1.JobSpec) error {
	if _, err := reference.ParseNormalizedNamed(spec.Image); err != nil {
		return errors.Wrapf(ErrInvalidInput, "spec.image %q is not a valid image reference: %v", spec.Image, err)
	}

	for _, name := range slices.Sorted(maps.Keys(spec.Env)) {
		if !envNamePattern.MatchString(name) {
			return errors.Wrapf(ErrInvalidInput, "spec.env name %q must contain only letters, digits and underscores, "+
				"and must not start with a digit", name)
		}
	}

	return nil
}

// RuntimeName names the object a new job gets on the cluster. It is derived
// from the database ID because job names are unique only per workspace, while
// a cluster namespace or Ray cluster is shared by workspaces.
func RuntimeName(job *v1.Job) string {
	return fmt.Sprintf("job-%d", job.ID)
}

// runtimeRef names the job's existing runtime object. Before the reference is
// stored, the object can only have the name Submit gives it.
func runtimeRef(job *v1.Job) string {
	if job.Status != nil && job.Status.RuntimeRef != "" {
		return job.Status.RuntimeRef
	}

	return RuntimeName(job)
}

// New picks the implementation by cluster type.
func New(cluster *v1.Cluster, acceleratorMgr accelerator.Manager) (Runner, error) {
	switch cluster.Spec.Type {
	case v1.KubernetesClusterType:
		return newKubernetesFromCluster(cluster, acceleratorMgr)
	case v1.SSHClusterType:
		return newRayFromCluster(cluster, acceleratorMgr)
	default:
		return nil, errors.Wrapf(ErrInvalidInput, "jobs are not supported on %q clusters", cluster.Spec.Type)
	}
}
