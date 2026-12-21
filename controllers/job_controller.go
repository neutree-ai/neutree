package controllers

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/jobrunner"
	"github.com/neutree-ai/neutree/pkg/scheme"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	jobRuntimeTimeout = 30 * time.Second

	// Artifact token lifetime. Fixed rather than derived from timeout_seconds,
	// which on Ray excludes queue time. Uploads stop once the job ends.
	artifactTokenTTL = 7 * 24 * time.Hour
)

type JobController struct {
	storage        storage.Storage
	jwtSecret      string
	apiExternalURL string
	newRunner      func(cluster *v1.Cluster) (jobrunner.Runner, error)
	syncHandler    func(job *v1.Job) error
}

type JobControllerOption struct {
	Storage        storage.Storage
	AcceleratorMgr accelerator.Manager
	// JwtSecret is the key that artifact upload tokens are derived from.
	JwtSecret string
	// APIExternalURL is where jobs reach neutree-api. Empty means jobs get no
	// artifact upload env.
	APIExternalURL string
}

func NewJobController(option *JobControllerOption) (*JobController, error) {
	c := &JobController{
		storage: option.Storage, jwtSecret: option.JwtSecret,
		apiExternalURL: strings.TrimSuffix(option.APIExternalURL, "/"),
		newRunner: func(cluster *v1.Cluster) (jobrunner.Runner, error) {
			return jobrunner.New(cluster, option.AcceleratorMgr)
		},
	}
	c.syncHandler = c.sync

	return c, nil
}

type jobReader struct {
	objectReader
}

// NewJobReader returns a reader that lists only the jobs with work left.
// Finished jobs are kept as history, so reconciling them all would cost one
// request per job on every sync.
func NewJobReader(s storage.ObjectStorage, sch *scheme.Scheme) ObjectReader {
	return &jobReader{objectReader{storage: s, obj: &v1.Job{}, scheme: sch}}
}

func (r *jobReader) List() (scheme.ObjectList, error) {
	list, err := r.objectReader.List()
	if err != nil {
		return nil, err
	}

	list.SetItems(slices.DeleteFunc(list.GetItems(), func(obj scheme.Object) bool {
		job, ok := obj.(*v1.Job)

		return ok && job.GetDeletionTimestamp() == "" && job.Status != nil && job.Status.Phase.IsTerminal()
	}))

	return list, nil
}

func (c *JobController) Reconcile(obj interface{}) error {
	job, ok := obj.(*v1.Job)
	if !ok {
		return errors.New("failed to assert obj to *v1.Job")
	}

	klog.V(4).Info("Reconcile job " + job.Metadata.WorkspaceName())

	return c.syncHandler(job)
}

func (c *JobController) sync(job *v1.Job) error {
	if job.Metadata != nil && job.Metadata.DeletionTimestamp != "" {
		return c.handleDeletion(job)
	}

	if job.Spec == nil || job.Metadata == nil {
		return nil
	}

	// A terminal status is final, so the runtime object may already be gone.
	if job.Status != nil && job.Status.Phase.IsTerminal() {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), jobRuntimeTimeout)
	defer cancel()

	cluster, err := c.getCluster(job)
	if err != nil {
		return c.reportTransient(job, errors.Wrap(err, "failed to get cluster"))
	}

	if job.Spec.Cancel {
		return c.cancel(ctx, job, cluster)
	}

	if cluster == nil {
		return c.fail(job, v1.JobReasonInvalidInput, "cluster "+job.Spec.Cluster+" not found")
	}

	runner, err := c.newRunner(cluster)
	if err != nil {
		if errors.Is(err, jobrunner.ErrInvalidInput) {
			return c.fail(job, v1.JobReasonInvalidInput, err.Error())
		}

		return c.reportTransient(job, err)
	}

	ref := ""
	if job.Status != nil {
		ref = job.Status.RuntimeRef
	}

	if ref == "" {
		env, err := c.artifactEnv(job)
		if err != nil {
			return c.reportTransient(job, err)
		}

		ref, err = runner.Submit(ctx, job, env)
		if err != nil {
			if errors.Is(err, jobrunner.ErrInvalidInput) {
				return c.fail(job, v1.JobReasonInvalidInput, err.Error())
			}

			return c.reportTransient(job, err)
		}
	}

	observed, err := runner.GetStatus(ctx, job)
	if err != nil {
		if errors.Is(err, jobrunner.ErrNotFound) {
			return c.fail(job, v1.JobReasonRuntimeSetup, "the job object disappeared from the cluster before it finished")
		}

		return c.reportTransient(job, err)
	}

	if observed.DeadlineExceeded {
		return c.timeout(ctx, job, runner, observed.ErrorMessage)
	}

	return c.writeObserved(job, ref, observed)
}

// artifactEnv tells the job where and how to upload its artifacts. The values
// stay out of the Job record; only the runtime object on the cluster has them.
func (c *JobController) artifactEnv(job *v1.Job) (map[string]string, error) {
	if c.apiExternalURL == "" {
		return nil, nil
	}

	token, err := auth.SignJobArtifactToken(c.jwtSecret, job.ID, job.Metadata.Workspace, time.Now().Add(artifactTokenTTL))
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"CONTROL_PLANE_ARTIFACT_URL": fmt.Sprintf("%s/api/v1/jobs/%s/%s/artifacts", c.apiExternalURL,
			url.PathEscape(job.Metadata.Workspace), url.PathEscape(job.Metadata.Name)),
		"CONTROL_PLANE_ARTIFACT_TOKEN": token,
	}, nil
}

// timeout fails the job only after the runtime confirms it stopped, so a job
// reported as timed out is not still using the cluster.
func (c *JobController) timeout(ctx context.Context, job *v1.Job, runner jobrunner.Runner, message string) error {
	if err := runner.Stop(ctx, job); err != nil {
		return c.reportTransient(job, errors.Wrap(err, "timeout reached"))
	}

	return c.fail(job, v1.JobReasonTimeout, message)
}

func (c *JobController) cancel(ctx context.Context, job *v1.Job, cluster *v1.Cluster) error {
	runner, err := c.runnerIfAny(cluster)
	if err != nil {
		return c.reportTransient(job, err)
	}

	if runner != nil {
		if err := runner.Stop(ctx, job); err != nil {
			// The phase stays until the runtime confirms the stop; see ErrStopping.
			if errors.Is(err, jobrunner.ErrStopping) {
				err = errors.Wrap(err, "cancelling")
			}

			return c.reportTransient(job, err)
		}
	}

	status := c.baseStatus(job)
	status.Phase = v1.JobPhaseCANCELLED
	status.Reason = v1.JobReasonCancelled
	status.ErrorMessage = ""
	status.CompletionTime = FormatStatusTime()

	return c.updateStatus(job, status)
}

// writeObserved copies what the cluster reported into status. The whole status
// is written every time: a partial PATCH of a composite column nulls the rest.
func (c *JobController) writeObserved(job *v1.Job, ref string, o *jobrunner.Status) error {
	status := c.baseStatus(job)
	status.RuntimeRef = ref
	status.Phase = o.Phase
	status.Reason = o.Reason
	status.ErrorMessage = o.ErrorMessage
	status.ExitCode = o.ExitCode
	status.CompletionTime = o.CompletionTime

	// The first start time wins: the runtime reports slightly different values
	// as the pod comes up, and the field should not flicker.
	if status.StartTime == "" {
		status.StartTime = o.StartTime
	}

	// Runtimes that cannot report when the job started (Ray) leave it empty.
	if status.StartTime == "" && status.Phase == v1.JobPhaseRUNNING {
		status.StartTime = FormatStatusTime()
	}

	if status.Phase.IsTerminal() && status.CompletionTime == "" {
		status.CompletionTime = FormatStatusTime()
	}

	return c.updateStatus(job, status)
}

func (c *JobController) fail(job *v1.Job, reason, message string) error {
	status := c.baseStatus(job)
	status.Phase = v1.JobPhaseFAILED
	status.Reason = reason
	status.ErrorMessage = message
	status.CompletionTime = FormatStatusTime()

	return c.updateStatus(job, status)
}

// reportTransient shows a retryable problem to the user and returns it so the
// next sync tries again. The phase is not changed. ErrStopping is an expected
// wait, not a failure: it is logged quietly and the periodic resync retries.
func (c *JobController) reportTransient(job *v1.Job, err error) error {
	status := c.baseStatus(job)
	if status.Phase == "" {
		status.Phase = v1.JobPhasePENDING
	}

	status.ErrorMessage = FormatErrorForStatus(err)

	if updateErr := c.updateStatus(job, status); updateErr != nil {
		klog.Errorf("failed to update job %s status: %v", job.Metadata.WorkspaceName(), updateErr)
	}

	if errors.Is(err, jobrunner.ErrStopping) {
		klog.V(2).Infof("job %s: %v", job.Metadata.WorkspaceName(), err)

		return nil
	}

	return err
}

// baseStatus starts from the stored status so fields this sync does not own
// (start time, runtime ref) survive the full-status write.
func (c *JobController) baseStatus(job *v1.Job) *v1.JobStatus {
	status := &v1.JobStatus{}
	if job.Status != nil {
		*status = *job.Status
		status.Reason = ""
		status.ErrorMessage = ""
		status.ExitCode = nil
		status.CompletionTime = ""
	}

	return status
}

func (c *JobController) updateStatus(job *v1.Job, status *v1.JobStatus) error {
	if job.Status != nil && sameJobStatus(job.Status, status) {
		return nil
	}

	if job.Status != nil && job.Status.Phase == status.Phase && job.Status.Reason == status.Reason &&
		job.Status.LastTransitionTime != "" {
		status.LastTransitionTime = job.Status.LastTransitionTime
	} else {
		status.LastTransitionTime = FormatStatusTime()
	}

	return c.storage.UpdateJob(strconv.Itoa(job.ID), &v1.Job{Status: status})
}

func sameJobStatus(a, b *v1.JobStatus) bool {
	return a.Phase == b.Phase && a.Reason == b.Reason && a.ErrorMessage == b.ErrorMessage &&
		ptr.Equal(a.ExitCode, b.ExitCode) && a.StartTime == b.StartTime && a.CompletionTime == b.CompletionTime && a.RuntimeRef == b.RuntimeRef
}

func (c *JobController) handleDeletion(job *v1.Job) error {
	isForceDelete := v1.IsForceDelete(job.Metadata.Annotations)

	if job.Status != nil && job.Status.Phase == v1.JobPhaseDELETED {
		klog.Infof("Job %s already marked as deleted, removing from DB", job.Metadata.WorkspaceName())

		err := c.storage.DeleteJob(strconv.Itoa(job.ID))
		if err != nil && !errors.Is(err, storage.ErrResourceNotFound) {
			return errors.Wrapf(err, "failed to delete job %s from DB", job.Metadata.WorkspaceName())
		}

		return nil
	}

	klog.Infof("Deleting job %s (force=%v)", job.Metadata.WorkspaceName(), isForceDelete)

	cleanupErr := c.cleanupRuntime(job)
	if errors.Is(cleanupErr, jobrunner.ErrStopping) && !isForceDelete {
		klog.V(2).Infof("job %s: waiting for the runtime to stop: %v", job.Metadata.WorkspaceName(), cleanupErr)

		return nil
	}

	if cleanupErr != nil && !isForceDelete {
		return errors.Wrapf(cleanupErr, "failed to clean up job %s", job.Metadata.WorkspaceName())
	}

	status := &v1.JobStatus{}
	if job.Status != nil {
		*status = *job.Status
	}

	status.Phase = v1.JobPhaseDELETED
	status.LastTransitionTime = FormatStatusTime()

	if err := c.storage.UpdateJob(strconv.Itoa(job.ID), &v1.Job{Status: status}); err != nil {
		return errors.Wrapf(err, "failed to update job %s status", job.Metadata.WorkspaceName())
	}

	LogForceDeletionWarning(isForceDelete, "job", job.Metadata.Workspace, job.Metadata.Name, cleanupErr)

	return nil
}

func (c *JobController) cleanupRuntime(job *v1.Job) error {
	if job.Spec == nil {
		return nil
	}

	cluster, err := c.getCluster(job)
	if err != nil {
		return err
	}

	runner, err := c.runnerIfAny(cluster)
	if err != nil || runner == nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), jobRuntimeTimeout)
	defer cancel()

	return runner.Cleanup(ctx, job)
}

// runnerIfAny returns nil, nil when nothing can be running: the cluster is gone
// or cannot run jobs. Neither may block cancelling or deleting a job.
func (c *JobController) runnerIfAny(cluster *v1.Cluster) (jobrunner.Runner, error) {
	if cluster == nil {
		return nil, nil
	}

	runner, err := c.newRunner(cluster)
	if errors.Is(err, jobrunner.ErrInvalidInput) {
		return nil, nil
	}

	return runner, err
}

// getCluster returns nil, nil when the cluster does not exist.
func (c *JobController) getCluster(job *v1.Job) (*v1.Cluster, error) {
	clusters, err := c.storage.ListCluster(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(job.Spec.Cluster)},
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(job.Metadata.Workspace)},
		},
	})
	if err != nil {
		return nil, err
	}

	if len(clusters) == 0 {
		return nil, nil
	}

	return &clusters[0], nil
}

// softDeleteJob hands a job to the job controller, which stops it and cleans up.
func softDeleteJob(s storage.Storage, job *v1.Job) error {
	if job.Metadata == nil || job.Metadata.DeletionTimestamp != "" {
		return nil
	}

	// metadata is a composite column, so the whole of it is sent.
	metadata := *job.Metadata
	metadata.DeletionTimestamp = time.Now().UTC().Format(time.RFC3339)

	if err := s.UpdateJob(strconv.Itoa(job.ID), &v1.Job{Metadata: &metadata}); err != nil {
		return errors.Wrapf(err, "failed to soft delete job %s", job.Metadata.WorkspaceName())
	}

	return nil
}
