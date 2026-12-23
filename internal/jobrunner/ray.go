package jobrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	pkgerrors "github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
	accpkg "github.com/neutree-ai/neutree/pkg/accelerator"
)

const (
	rayJobIDLabelKey = "neutree.ai/job-id"
	acceleratorCPU   = "cpu"
	// Ray puts the last log lines in the failure message; the tail has the cause.
	maxErrorMessageBytes = 2000
	maxLastLineRunes     = 300
)

type rayRunner struct {
	dashboard      dashboard.DashboardService
	cluster        *v1.Cluster
	acceleratorMgr accelerator.Manager
}

func newRayFromCluster(c *v1.Cluster, mgr accelerator.Manager) (Runner, error) {
	// Not ErrInvalidInput: the cluster may still be coming up.
	if c.Status == nil || c.Status.Phase != v1.ClusterPhaseRunning || c.Status.DashboardURL == "" {
		return nil, fmt.Errorf("cluster %s is not running or has no dashboard URL", c.Metadata.Name)
	}

	return newRay(dashboard.NewDashboardService(c.Status.DashboardURL), c, mgr), nil
}

func newRay(svc dashboard.DashboardService, c *v1.Cluster, mgr accelerator.Manager) *rayRunner {
	return &rayRunner{dashboard: svc, cluster: c, acceleratorMgr: mgr}
}

func (r *rayRunner) Submit(_ context.Context, job *v1.Job, env map[string]string) (string, error) {
	req, err := r.render(job, env)
	if err != nil {
		return "", err
	}

	if err := r.dashboard.SubmitJob(*req); err != nil && !isAlreadyExists(err) {
		return "", err
	}

	return req.SubmissionID, nil
}

// Ray answers a duplicate submission_id with a 500 whose body is the Python
// ValueError, not with a 4xx.
func isAlreadyExists(err error) bool {
	var reqErr *dashboard.RequestError
	return errors.As(err, &reqErr) && strings.Contains(reqErr.Body, "already exists")
}

func isNotFound(err error) bool {
	var reqErr *dashboard.RequestError
	return errors.As(err, &reqErr) && reqErr.StatusCode == http.StatusNotFound
}

func (r *rayRunner) render(job *v1.Job, platformEnv map[string]string) (*dashboard.JobSubmitRequest, error) {
	if job.Spec == nil || job.Metadata == nil {
		return nil, pkgerrors.Wrap(ErrInvalidInput, "job has no spec")
	}

	if len(job.Spec.Command) == 0 {
		return nil, pkgerrors.Wrap(ErrInvalidInput, "job has no command")
	}

	if err := ValidateSpec(job.Spec); err != nil {
		return nil, err
	}

	req := &dashboard.JobSubmitRequest{
		SubmissionID: RuntimeName(job),
		Entrypoint:   shellJoin(job.Spec.Command),
	}

	runOptions := envRunOptions(job.Spec.Env, platformEnv)

	if spec := job.Spec.Resources; spec != nil {
		res, err := r.convertResources(spec)
		if err != nil {
			return nil, pkgerrors.Wrap(ErrInvalidInput, err.Error())
		}

		req.EntrypointNumCPUs = res.NumCPUs
		req.EntrypointNumGPUs = res.NumGPUs
		req.EntrypointMemory = int64(res.Memory)
		req.EntrypointResources = res.Resources

		if accType := spec.GetAcceleratorType(); accType != "" && accType != acceleratorCPU {
			// Same as the endpoint's engine container: without these the
			// accelerator device is not visible inside the container.
			opts, err := r.acceleratorMgr.GetEngineContainerRunOptions(accType)
			if err != nil {
				return nil, pkgerrors.Wrap(ErrInvalidInput, err.Error())
			}

			runOptions = append(runOptions, opts...)
		}
	}

	// Name and label make the container recognizable on the node; --rm keeps
	// finished jobs from piling up there.
	runOptions = append(runOptions, "--rm",
		"--name", RuntimeName(job), "--label", fmt.Sprintf("%s=%d", rayJobIDLabelKey, job.ID))

	req.RuntimeEnv = map[string]interface{}{
		"container": map[string]interface{}{"image": job.Spec.Image, "run_options": runOptions},
	}

	return req, nil
}

// envRunOptions passes env as quoted container options, so every value reaches
// the container unchanged and is set only there, not in the process that starts
// the container.
func envRunOptions(jobEnv, platformEnv map[string]string) []string {
	env := map[string]string{}
	maps.Copy(env, jobEnv)
	maps.Copy(env, platformEnv)

	opts := make([]string, 0, 2*len(env))
	for _, name := range slices.Sorted(maps.Keys(env)) {
		opts = append(opts, "--env", shellQuote(name+"="+env[name]))
	}

	return opts
}

// convertResources mirrors the orchestrator's endpoint conversion, which is
// not exported: CPU and memory first, then the accelerator plugin.
func (r *rayRunner) convertResources(spec *v1.ResourceSpec) (*v1.RayResourceSpec, error) {
	res := &v1.RayResourceSpec{Resources: map[string]float64{}}

	if cpu := spec.GetCPUCount(); cpu > 0 {
		res.NumCPUs = cpu
	}

	if mem := spec.GetMemoryInGB(); mem > 0 {
		res.Memory = mem * plugin.BytesPerGiB
	}

	if accType := spec.GetAcceleratorType(); accType != "" {
		converter, ok := r.acceleratorMgr.GetConverter(accType)
		if !ok {
			return nil, fmt.Errorf("no converter found for accelerator type: %s", accType)
		}

		out, err := converter.ConvertToRay(accpkg.ConvertInput{Cluster: r.cluster, Spec: spec})
		if err != nil {
			return nil, fmt.Errorf("conversion failed for %s: %w", accType, err)
		}

		if out != nil {
			res.NumGPUs += out.NumGPUs
			res.NumCPUs += out.NumCPUs
			res.Memory += out.Memory
			maps.Copy(res.Resources, out.Resources)
		}
	}

	for key, v := range spec.GetCustomResources() {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid custom resource %s=%q: %w", key, v, err)
		}

		res.Resources[key] = f
	}

	return res, nil
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}

	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellJoin quotes each argument so Ray's shell passes it through unchanged.
func shellJoin(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = shellQuote(a)
	}

	return strings.Join(parts, " ")
}

func (r *rayRunner) getJob(job *v1.Job) (*dashboard.JobDetails, error) {
	details, err := r.dashboard.GetJob(runtimeRef(job))
	if isNotFound(err) {
		return nil, ErrNotFound
	}

	return details, err
}

func (r *rayRunner) GetStatus(_ context.Context, job *v1.Job) (*Status, error) {
	details, err := r.getJob(job)
	if err != nil {
		return nil, err
	}

	return statusFromRay(details, job), nil
}

// statusFromRay leaves StartTime empty while the job is not finished: Ray's
// start_time is the submission time, and the controller counts the timeout
// from the first observed Running. Ray has no field closer to the real start,
// so it is only a fallback for jobs that finished between two syncs; the
// controller keeps a start time it already has.
func statusFromRay(d *dashboard.JobDetails, job *v1.Job) *Status {
	st := &Status{}

	if d.EndTime > 0 {
		st.CompletionTime = time.UnixMilli(d.EndTime).UTC().Format(time.RFC3339)
	}

	if d.IsTerminal() && d.StartTime > 0 {
		st.StartTime = time.UnixMilli(d.StartTime).UTC().Format(time.RFC3339)
	}

	switch d.Status {
	case dashboard.JobStatusPending:
		st.Phase = v1.JobPhasePENDING
	case dashboard.JobStatusRunning:
		st.Phase = v1.JobPhaseRUNNING

		if timedOut(job) {
			st.DeadlineExceeded = true
			st.ErrorMessage = timeoutMessage(job)
		}
	case dashboard.JobStatusSucceeded:
		zero := 0
		st.Phase = v1.JobPhaseSUCCEEDED
		st.ExitCode = &zero
	case dashboard.JobStatusStopped:
		// Cancel never reaches here (the controller stops watching), so this
		// is the controller's timeout stop or an outside stop. Telling them
		// apart by run time survives a controller restart.
		st.Phase = v1.JobPhaseFAILED

		if timedOut(job) {
			st.Reason = v1.JobReasonTimeout
			st.ErrorMessage = timeoutMessage(job)
		} else {
			st.Reason = v1.JobReasonRuntimeSetup
			st.ErrorMessage = "stopped outside the control plane"
		}
	default: // FAILED, or a status this version does not know
		st.Phase = v1.JobPhaseFAILED

		if d.ErrorType == dashboard.JobErrorTypeCommandError {
			// Ray appends the log tail to the message; its last line is the cause.
			st.ErrorMessage = lastLine(d.Message)
			st.Reason = v1.JobReasonExitCode
			st.ExitCode = d.DriverExitCode
		} else {
			st.ErrorMessage = tail(d.Message, maxErrorMessageBytes)
			// RUNTIME_ENV_SETUP_FAILURE (image pull, image without Ray) and
			// supervisor errors: the command did not get to report a result.
			st.Reason = v1.JobReasonRuntimeSetup
		}
	}

	return st
}

// timedOut counts from the first observed Running, so queueing is not counted.
func timedOut(job *v1.Job) bool {
	t := job.Spec.TimeoutSeconds
	if t == nil || *t <= 0 || job.Status == nil || job.Status.StartTime == "" {
		return false
	}

	start, err := time.Parse(time.RFC3339, job.Status.StartTime)

	return err == nil && time.Since(start) >= time.Duration(*t)*time.Second
}

func timeoutMessage(job *v1.Job) string {
	return fmt.Sprintf("the job exceeded its timeout of %d seconds", *job.Spec.TimeoutSeconds)
}

// lastLine returns the last non-empty line of s, cut to maxLastLineRunes.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])

	if r := []rune(line); len(r) > maxLastLineRunes {
		return string(r[:maxLastLineRunes]) + "..."
	}

	return line
}

func tail(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}

	s = s[len(s)-max:]
	for !utf8.RuneStart(s[0]) {
		s = s[1:]
	}

	return "..." + s
}

// Stop asks Ray to stop the job. A running job returns ErrStopping until Ray
// reports a terminal state. A pending job returns nil as soon as Ray accepts
// the request: Ray remembers it and ends the job without finishing it once it
// gets resources.
func (r *rayRunner) Stop(_ context.Context, job *v1.Job) error {
	details, err := r.requestStop(job)
	if errors.Is(err, ErrNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	if details.Status == dashboard.JobStatusRunning {
		return ErrStopping
	}

	return nil
}

// requestStop returns the job state after the request, or ErrNotFound if the
// job is gone.
func (r *rayRunner) requestStop(job *v1.Job) (*dashboard.JobDetails, error) {
	details, err := r.getJob(job)
	if err != nil || details.IsTerminal() {
		return details, err
	}

	if err := r.dashboard.StopJob(runtimeRef(job)); err != nil {
		return nil, err
	}

	return r.getJob(job)
}

// Cleanup removes Ray's record. Ray refuses to delete a job that is not
// terminal, so the job is stopped first and ErrStopping is returned until it is.
func (r *rayRunner) Cleanup(_ context.Context, job *v1.Job) error {
	details, err := r.requestStop(job)
	if errors.Is(err, ErrNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	if !details.IsTerminal() {
		return ErrStopping
	}

	if err := r.dashboard.DeleteJob(runtimeRef(job)); err != nil && !isNotFound(err) {
		return err
	}

	return nil
}

func (r *rayRunner) Logs(ctx context.Context, job *v1.Job, opts LogOptions) (io.ReadCloser, error) {
	logs, err := r.dashboard.GetJobLogs(ctx, runtimeRef(job))
	if err != nil {
		if isNotFound(err) {
			return nil, ErrNotFound
		}

		return nil, err
	}

	if opts.TailLines != nil {
		logs = lastLines(logs, *opts.TailLines)
	}

	return io.NopCloser(strings.NewReader(logs)), nil
}

func lastLines(s string, n int64) string {
	if n <= 0 {
		return ""
	}

	// A trailing newline ends the last line; it does not start another one.
	i := len(strings.TrimSuffix(s, "\n"))
	for ; n > 0; n-- {
		i = strings.LastIndexByte(s[:i], '\n')
		if i < 0 {
			return s
		}
	}

	return s[i+1:]
}
