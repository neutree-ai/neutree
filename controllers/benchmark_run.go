package controllers

import (
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/gateway"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	benchmarkURLEnv = "CONTROL_PLANE_BENCHMARK_URL"

	// The load generator needs more CPU for a high concurrency; without it, its
	// own delay shows up in the latencies.
	benchmarkJobCPU             = "2"
	benchmarkJobHighCPU         = "4"
	benchmarkHighCPUConcurrency = 128 // the highest one that 2 CPUs serve
	benchmarkJobMemory          = "4"

	// The job timeout only stops a stuck tool, so it leaves room around the
	// level timeouts: to end a level, and to prepare.
	benchmarkLevelSlackSeconds = 600
	benchmarkSetupSeconds      = 1800

	// The gateway drops the key on its own after the job timeout and this.
	benchmarkKeyMargin = time.Hour

	// How long a cancelled or deleted benchmark waits for its job to stop.
	benchmarkStopTimeout = time.Minute
)

// Exit codes of llm-bench run that have their own reason.
var benchmarkExitReasons = map[int]string{
	10: v1.BenchmarkReasonRequestsTooLong,
	11: v1.BenchmarkReasonEndpointUnreachable,
	12: v1.BenchmarkReasonNoSuccessfulRequests,
	13: v1.BenchmarkReasonDatasetUnavailable,
}

func (c *BenchmarkController) start(benchmark *v1.Benchmark, status *v1.BenchmarkStatus) error {
	if c.apiExternalURL == "" {
		return c.end(benchmark, status, v1.BenchmarkReasonNotConfigured,
			"neutree-core has no --api-external-url, so a job cannot reach the control plane")
	}

	endpoint, err := c.findEndpoint(benchmark)
	if err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	if endpoint == nil {
		return c.end(benchmark, status, v1.BenchmarkReasonInvalidTarget, fmt.Sprintf("endpoint %s not found", benchmark.Spec.Endpoint))
	}

	if endpoint.Status == nil || endpoint.Status.Phase != v1.EndpointPhaseRUNNING || len(endpoint.Status.ServedModels) == 0 {
		return c.end(benchmark, status, v1.BenchmarkReasonInvalidTarget, fmt.Sprintf("endpoint %s is not running", benchmark.Spec.Endpoint))
	}

	image, problem, err := llmBenchImage(c.storage, benchmark.Metadata.Workspace, endpoint.Spec.Cluster)
	if err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	if problem != "" {
		return c.end(benchmark, status, v1.BenchmarkReasonInvalidTarget, problem)
	}

	datasets, err := c.storage.ListDataset(byWorkspaceName(benchmark.Metadata.Workspace, benchmark.Spec.Dataset))
	if err != nil {
		return c.reportTransient(benchmark, status, errors.Wrap(err, "failed to get the dataset"))
	}

	if len(datasets) == 0 || datasets[0].GetDeletionTimestamp() != "" || datasets[0].Spec == nil ||
		datasets[0].Status == nil || datasets[0].Status.Phase != v1.DatasetPhaseREADY {
		return c.end(benchmark, status, v1.BenchmarkReasonDatasetUnavailable,
			fmt.Sprintf("dataset %s was deleted or is not ready", benchmark.Spec.Dataset))
	}

	want := c.job(benchmark, endpoint.Spec.Cluster, image.ref)

	job, problem, imageMissing, err := benchmarkJob(benchmark).claim(c.storage, c.imageService, want, image)
	if err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	if imageMissing {
		return c.end(benchmark, status, v1.BenchmarkReasonImageNotFound, problem)
	}

	if problem != "" {
		return c.end(benchmark, status, v1.BenchmarkReasonJobFailed, problem)
	}

	status.Phase = v1.BenchmarkPhaseRUNNING
	status.ErrorMessage = ""
	status.JobID = job.ID
	status.Target = benchmarkTarget(endpoint)
	status.Dataset = benchmarkDataset(&datasets[0])
	status.Levels = waitingLevels(benchmark.Spec)

	// The job ID is stored before the identity exists, so there is never an
	// identity whose key the control plane cannot derive again.
	if err := c.updateStatus(benchmark, status); err != nil {
		return err
	}

	return c.syncIdentity(benchmark, status.JobID)
}

func (c *BenchmarkController) job(benchmark *v1.Benchmark, cluster, image string) *v1.Job {
	cpu, memory, timeout := benchmarkJobCPUs(benchmark.Spec), benchmarkJobMemory, benchmarkJobTimeoutSeconds(benchmark.Spec)
	owned := benchmarkJob(benchmark)

	return &v1.Job{
		APIVersion: "v1",
		Kind:       "Job",
		Metadata: &v1.Metadata{
			Name:      owned.name,
			Workspace: owned.workspace,
			// Hides the job in the UI's job list. It grants nothing.
			Labels: map[string]string{ownerKindLabel: "Benchmark"},
		},
		Spec: &v1.JobSpec{
			Cluster:        cluster,
			Image:          image,
			Command:        []string{"llm-bench", "run"},
			Env:            map[string]string{owned.urlEnv: c.apiExternalURL + owned.urlPath},
			Resources:      &v1.ResourceSpec{CPU: &cpu, Memory: &memory},
			TimeoutSeconds: &timeout,
		},
	}
}

func (c *BenchmarkController) track(benchmark *v1.Benchmark, status *v1.BenchmarkStatus) error {
	job, err := c.storage.GetJob(strconv.Itoa(status.JobID))
	if err != nil && !errors.Is(err, storage.ErrResourceNotFound) {
		return c.reportTransient(benchmark, status, errors.Wrap(err, "failed to get the benchmark job"))
	}

	if err != nil || (job.Metadata != nil && job.Metadata.DeletionTimestamp != "") {
		return c.end(benchmark, status, v1.BenchmarkReasonJobFailed, "the benchmark job was deleted")
	}

	jobStatus := v1.JobStatus{}
	if job.Status != nil {
		jobStatus = *job.Status
	}

	switch jobStatus.Phase {
	case v1.JobPhaseSUCCEEDED:
		return c.end(benchmark, status, "", "")
	case v1.JobPhaseCANCELLED:
		return c.end(benchmark, status, v1.BenchmarkReasonJobFailed, "the benchmark job was cancelled")
	case v1.JobPhaseFAILED:
		reason := v1.BenchmarkReasonJobFailed

		if jobStatus.Reason == v1.JobReasonExitCode && jobStatus.ExitCode != nil {
			if known, ok := benchmarkExitReasons[*jobStatus.ExitCode]; ok {
				reason = known
			}
		}

		return c.end(benchmark, status, reason, jobStatus.ErrorMessage)
	}

	// Only a job that still runs needs its endpoint.
	endpoint, err := c.findEndpoint(benchmark)
	if err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	if endpoint == nil {
		return c.end(benchmark, status, v1.BenchmarkReasonInvalidTarget, "the endpoint was deleted during the benchmark")
	}

	if err := c.syncIdentity(benchmark, status.JobID); err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	if _, err := c.readResult(benchmark, status); err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	status.ErrorMessage = c.redact(benchmark, status.JobID, jobStatus.ErrorMessage)

	return c.updateStatus(benchmark, status)
}

// end finishes a benchmark. An empty reason means that the job succeeded. The
// identity goes before the final phase is stored, so a crash in between
// repeats its deletion.
func (c *BenchmarkController) end(benchmark *v1.Benchmark, status *v1.BenchmarkStatus, reason, message string) error {
	valid, err := c.readResult(benchmark, status)
	if err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	if reason == "" {
		switch {
		case !valid:
			reason, message = v1.BenchmarkReasonJobFailed, "the benchmark job uploaded no valid result.json"
		case !anySucceeded(status.Levels):
			reason, message = v1.BenchmarkReasonNoSuccessfulRequests, "no request succeeded"
		}
	}

	if err := c.gw.DeleteBenchmarkIdentity(benchmark.ID); err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	// The job of a deleted endpoint may still run. It is cancelled, not
	// deleted, so that its logs stay.
	if reason != "" {
		if err := c.cancelJob(status.JobID); err != nil {
			return c.reportTransient(benchmark, status, err)
		}
	}

	status.Phase = v1.BenchmarkPhaseSUCCEEDED
	if reason != "" {
		status.Phase = v1.BenchmarkPhaseFAILED
	}

	status.Reason = reason
	status.ErrorMessage = c.redact(benchmark, status.JobID, message)
	closeLevels(status)

	return c.updateStatus(benchmark, status)
}

// stop ends a benchmark that the user cancelled or deleted. The job stops
// before the identity goes: the gateway logs requests without a valid identity
// as failed calls of the endpoint.
func (c *BenchmarkController) stop(benchmark *v1.Benchmark, status *v1.BenchmarkStatus, phase v1.BenchmarkPhase) error {
	stopped, err := c.stopJob(benchmark, status.JobID)
	if err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	if _, err := c.readResult(benchmark, status); err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	if !stopped {
		status.ErrorMessage = ""

		return c.updateStatus(benchmark, status)
	}

	if err := c.gw.DeleteBenchmarkIdentity(benchmark.ID); err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	if err := benchmarkJob(benchmark).release(c.storage, status.JobID); err != nil {
		return c.reportTransient(benchmark, status, err)
	}

	status.Phase = phase
	status.ErrorMessage = ""
	status.JobID = 0

	if phase == v1.BenchmarkPhaseCANCELLED {
		status.Reason = v1.BenchmarkReasonCancelled
		closeLevels(status)
	}

	if err := c.updateStatus(benchmark, status); err != nil {
		return err
	}

	c.stopping.Delete(benchmark.ID)

	return nil
}

// stopJob cancels the job and reports whether it has stopped. After
// benchmarkStopTimeout, for example when the cluster is unreachable, the answer
// is yes. The wait starts again when neutree-core restarts.
func (c *BenchmarkController) stopJob(benchmark *v1.Benchmark, jobID int) (bool, error) {
	if jobID == 0 { // no identity exists before the job ID is stored
		return true, nil
	}

	if err := c.cancelJob(jobID); err != nil {
		return false, err
	}

	job, err := c.storage.GetJob(strconv.Itoa(jobID))
	if errors.Is(err, storage.ErrResourceNotFound) {
		return true, nil
	}

	if err != nil {
		return false, errors.Wrap(err, "failed to get the benchmark job")
	}

	// The job controller writes these phases only after the runtime stopped.
	if job.Status != nil && (job.Status.Phase.IsTerminal() || job.Status.Phase == v1.JobPhaseDELETED) {
		return true, nil
	}

	since, _ := c.stopping.LoadOrStore(benchmark.ID, c.now())
	if start, _ := since.(time.Time); c.now().Sub(start) < benchmarkStopTimeout {
		return false, nil
	}

	klog.Warningf("Benchmark %s: its job did not stop within %s", benchmark.Metadata.WorkspaceName(), benchmarkStopTimeout)

	return true, nil
}

// cleanUp removes the job of a successful benchmark. job_id is kept until
// then, so an interrupted cleanup is repeated.
func (c *BenchmarkController) cleanUp(benchmark *v1.Benchmark, status *v1.BenchmarkStatus) error {
	if benchmarkFinished(status) {
		return nil
	}

	if err := benchmarkJob(benchmark).release(c.storage, status.JobID); err != nil {
		return err
	}

	status.JobID = 0

	return c.updateStatus(benchmark, status)
}

func (c *BenchmarkController) cancelJob(jobID int) error {
	if jobID == 0 {
		return nil
	}

	job, err := c.storage.GetJob(strconv.Itoa(jobID))
	if errors.Is(err, storage.ErrResourceNotFound) {
		return nil
	}

	if err != nil {
		return errors.Wrap(err, "failed to get the benchmark job")
	}

	if job.Spec == nil || job.Spec.Cancel || job.Ended() {
		return nil
	}

	// spec is a composite column, so the whole of it is sent.
	spec := *job.Spec
	spec.Cancel = true

	return errors.Wrap(c.storage.UpdateJob(strconv.Itoa(jobID), &v1.Job{Spec: &spec}), "failed to cancel the benchmark job")
}

func (c *BenchmarkController) syncIdentity(benchmark *v1.Benchmark, jobID int) error {
	key, err := auth.BenchmarkGatewayKey(c.jwtSecret, benchmark.ID, jobID)
	if err != nil {
		return err
	}

	return c.gw.SyncBenchmarkIdentity(&gateway.BenchmarkIdentity{
		BenchmarkID: benchmark.ID,
		Workspace:   benchmark.Metadata.Workspace,
		Endpoint:    benchmark.Spec.Endpoint,
		Key:         key,
		TTL:         time.Duration(benchmarkJobTimeoutSeconds(benchmark.Spec))*time.Second + benchmarkKeyMargin,
	})
}

// findEndpoint returns nil when the endpoint does not exist or is being deleted.
func (c *BenchmarkController) findEndpoint(benchmark *v1.Benchmark) (*v1.Endpoint, error) {
	endpoints, err := c.storage.ListEndpoint(byWorkspaceName(benchmark.Metadata.Workspace, benchmark.Spec.Endpoint))
	if err != nil {
		return nil, errors.Wrap(err, "failed to get the endpoint")
	}

	if len(endpoints) == 0 || endpoints[0].Spec == nil || endpoints[0].GetDeletionTimestamp() != "" {
		return nil, nil //nolint:nilnil
	}

	return &endpoints[0], nil
}

func benchmarkJob(benchmark *v1.Benchmark) ownedJob {
	return ownedJob{
		kind:      "benchmark",
		workspace: benchmark.Metadata.Workspace,
		name:      "benchmark-" + strconv.Itoa(benchmark.ID),
		urlEnv:    benchmarkURLEnv,
		urlPath: fmt.Sprintf("/api/v1/benchmarks/%s/%s",
			url.PathEscape(benchmark.Metadata.Workspace), url.PathEscape(benchmark.Metadata.Name)),
	}
}

func benchmarkJobCPUs(spec *v1.BenchmarkSpec) string {
	for _, level := range spec.Levels {
		if level.Concurrency > benchmarkHighCPUConcurrency {
			return benchmarkJobHighCPU
		}
	}

	return benchmarkJobCPU
}

func benchmarkJobTimeoutSeconds(spec *v1.BenchmarkSpec) int {
	level := benchmarkLevelSlackSeconds
	if spec.LevelTimeoutSeconds != nil { // the database fills in the default
		level += *spec.LevelTimeoutSeconds
	}

	return len(spec.Levels)*level + benchmarkSetupSeconds
}

func benchmarkTarget(endpoint *v1.Endpoint) *v1.BenchmarkTarget {
	target := &v1.BenchmarkTarget{
		Cluster:     endpoint.Spec.Cluster,
		ServedModel: endpoint.Status.ServedModels[0],
		EngineArgs:  endpoint.Spec.Variables["engine_args"],
		Replicas:    1,
		Resources:   endpoint.Spec.Resources,
	}

	if endpoint.Spec.Model != nil {
		target.Model, target.ModelVersion = endpoint.Spec.Model.Name, endpoint.Spec.Model.Version
	}

	if endpoint.Spec.Engine != nil {
		target.Engine, target.EngineVersion = endpoint.Spec.Engine.Engine, endpoint.Spec.Engine.Version
	}

	if endpoint.Spec.Replicas.Num != nil {
		target.Replicas = *endpoint.Spec.Replicas.Num
	}

	return target
}

func benchmarkDataset(dataset *v1.Dataset) *v1.BenchmarkDataset {
	snapshot := &v1.BenchmarkDataset{
		ID:            dataset.ID,
		Name:          dataset.Metadata.Name,
		DisplayName:   dataset.Metadata.DisplayName,
		SourceType:    dataset.Spec.SourceType,
		ContentSHA256: dataset.Status.ContentSHA256,
	}

	if dataset.Status.Summary != nil {
		summary := *dataset.Status.Summary
		summary.InputHistogram, summary.OutputHistogram = nil, nil
		snapshot.Summary = &summary
	}

	return snapshot
}
