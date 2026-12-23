package jobrunner

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/mocks"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
	dashmocks "github.com/neutree-ai/neutree/internal/ray/dashboard/mocks"
)

func rayCluster() *v1.Cluster {
	return &v1.Cluster{
		Metadata: &v1.Metadata{Name: "ray", Workspace: "default"},
		Spec:     &v1.ClusterSpec{Type: v1.SSHClusterType},
		Status:   &v1.ClusterStatus{Phase: v1.ClusterPhaseRunning, DashboardURL: "http://127.0.0.1:8265"},
	}
}

func newTestRay(mgr *mocks.MockManager) (*rayRunner, *dashmocks.MockDashboardService) {
	svc := &dashmocks.MockDashboardService{}

	return newRay(svc, rayCluster(), mgr), svc
}

func reqErr(code int, body string) error {
	return &dashboard.RequestError{StatusCode: code, Status: "x", Body: body}
}

// submitRay submits job and returns the request that Ray got.
func submitRay(t *testing.T, r *rayRunner, svc *dashmocks.MockDashboardService, job *v1.Job, env map[string]string) dashboard.JobSubmitRequest {
	t.Helper()

	var got dashboard.JobSubmitRequest

	svc.On("SubmitJob", mock.Anything).Run(func(a mock.Arguments) { got = a.Get(0).(dashboard.JobSubmitRequest) }).Return(nil)

	ref, err := r.Submit(context.Background(), job, env)
	require.NoError(t, err)
	assert.Equal(t, "job-42", ref)

	return got
}

func TestShellJoin(t *testing.T) {
	assert.Equal(t, "echo ok", shellJoin([]string{"echo", "ok"}))
	assert.Equal(t, `sh -c 'echo "a b"; exit 3'`, shellJoin([]string{"sh", "-c", `echo "a b"; exit 3`}))
	assert.Equal(t, `echo 'it'\''s' '' '$HOME' 'a;b'`, shellJoin([]string{"echo", "it's", "", "$HOME", "a;b"}))
}

func TestRaySubmitRendersRequest(t *testing.T) {
	r, svc := newTestRay(nil)
	job := testJob()
	job.Spec.Command = []string{"python", "-c", "print('hi')"}

	got := submitRay(t, r, svc, job, nil)
	assert.Equal(t, "job-42", got.SubmissionID)
	assert.Equal(t, `python -c 'print('\''hi'\'')'`, got.Entrypoint)
	assert.NotContains(t, got.RuntimeEnv, "env_vars")
	assert.Equal(t, map[string]interface{}{
		"image":       "busybox:1.36",
		"run_options": []string{"--env", "A=1", "--env", "B=2", "--rm", "--name", "job-42", "--label", "neutree.ai/job-id=42"},
	}, got.RuntimeEnv["container"])
	assert.Zero(t, got.EntrypointNumGPUs)
}

func TestRaySubmitSetsPlatformEnv(t *testing.T) {
	r, svc := newTestRay(nil)
	job := testJob()
	job.Spec.Env["CONTROL_PLANE_ARTIFACT_TOKEN"] = "user-set"

	got := submitRay(t, r, svc, job, map[string]string{"CONTROL_PLANE_ARTIFACT_URL": "http://api/x", "CONTROL_PLANE_ARTIFACT_TOKEN": "tok"})
	assert.Equal(t, []string{
		"--env", "A=1", "--env", "B=2", "--env", "CONTROL_PLANE_ARTIFACT_TOKEN=tok", "--env", "CONTROL_PLANE_ARTIFACT_URL=http://api/x",
	}, rayRunOptions(got)[:8])
	assert.Equal(t, "user-set", job.Spec.Env["CONTROL_PLANE_ARTIFACT_TOKEN"], "the job spec must not be changed")
}

func rayRunOptions(req dashboard.JobSubmitRequest) []string {
	return req.RuntimeEnv["container"].(map[string]interface{})["run_options"].([]string)
}

// The options are part of a command that bash runs.
func TestRayEnvSurvivesTheShell(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}

	r, svc := newTestRay(nil)
	job := testJob()
	job.Spec.Env = map[string]string{
		"QUOTES": `it's "quoted"`, "SPACES": "  a  b ", "DOLLAR": "$HOME ${HOME} $(echo x) `echo y`",
		"LINES": "a\nb\n", "BACKSLASH": `a\b\'`, "CHINESE": "中文，值", "EMPTY": "", "GLOB": "* ; & | > #", "EQUALS": "a=b=c",
	}

	got := submitRay(t, r, svc, job, nil)

	out, err := exec.Command(bash, "-c", `printf '%s\0' `+strings.Join(rayRunOptions(got), " ")).Output()
	require.NoError(t, err)

	env := map[string]string{}
	args := strings.Split(string(out), "\x00")

	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--env" {
			name, value, _ := strings.Cut(args[i+1], "=")
			env[name] = value
		}
	}

	assert.Equal(t, job.Spec.Env, env)
}

func TestRaySubmitGPUResources(t *testing.T) {
	mgr := &mocks.MockManager{}
	accType := string(v1.AcceleratorTypeNVIDIAGPU)
	mgr.On("GetConverter", accType).Return(plugin.NewGPUConverter(), true)
	mgr.On("GetEngineContainerRunOptions", accType).Return([]string{"--runtime=nvidia", "-e", "NVIDIA_VISIBLE_DEVICES=all"}, nil)

	r, svc := newTestRay(mgr)
	job := testJob()
	job.Spec.Resources = &v1.ResourceSpec{
		CPU: ptr.To("2"), Memory: ptr.To("4"), GPU: ptr.To("1"),
		Accelerator: map[string]string{v1.AcceleratorTypeKey: accType, v1.AcceleratorProductKey: "L40S"},
	}

	got := submitRay(t, r, svc, job, nil)

	assert.Equal(t, float64(1), got.EntrypointNumGPUs)
	assert.Equal(t, float64(2), got.EntrypointNumCPUs)
	assert.Equal(t, int64(4*plugin.BytesPerGiB), got.EntrypointMemory)

	assert.Equal(t, []string{"--env", "A=1", "--env", "B=2", "--runtime=nvidia", "-e", "NVIDIA_VISIBLE_DEVICES=all", "--rm",
		"--name", "job-42", "--label", "neutree.ai/job-id=42"}, rayRunOptions(got))
}

func TestRaySubmitIsIdempotent(t *testing.T) {
	r, svc := newTestRay(nil)
	svc.On("SubmitJob", mock.Anything).Return(reqErr(500, "ValueError: Job with submission_id x already exists."))

	ref, err := r.Submit(context.Background(), testJob(), nil)
	require.NoError(t, err)
	assert.Equal(t, "job-42", ref)
}

func TestRaySubmitErrors(t *testing.T) {
	r, svc := newTestRay(nil)
	svc.On("SubmitJob", mock.Anything).Return(reqErr(500, "boom"))

	_, err := r.Submit(context.Background(), testJob(), nil)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInvalidInput)

	job := testJob()
	job.Spec.Command = nil
	_, err = r.Submit(context.Background(), job, nil)
	assert.ErrorIs(t, err, ErrInvalidInput)

	mgr := &mocks.MockManager{}
	mgr.On("GetConverter", mock.Anything).Return(nil, false)
	r2, _ := newTestRay(mgr)
	job = testJob()
	job.Spec.Resources = &v1.ResourceSpec{Accelerator: map[string]string{v1.AcceleratorTypeKey: "unknown"}}
	_, err = r2.Submit(context.Background(), job, nil)
	assert.ErrorIs(t, err, ErrInvalidInput)
}

func TestRaySubmitRejectsNonNumericCustomResource(t *testing.T) {
	r, svc := newTestRay(nil)
	job := testJob()
	job.Spec.Resources = &v1.ResourceSpec{}
	job.Spec.Resources.AddCustomResource("rdma", "2Mi")

	_, err := r.Submit(context.Background(), job, nil)
	assert.ErrorIs(t, err, ErrInvalidInput)
	svc.AssertNotCalled(t, "SubmitJob", mock.Anything)
}

func TestNewRayNeedsRunningCluster(t *testing.T) {
	c := rayCluster()
	c.Status.DashboardURL = ""
	_, err := New(c, nil)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInvalidInput)

	c = rayCluster()
	c.Status.Phase = v1.ClusterPhaseInitializing
	_, err = New(c, nil)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrInvalidInput)

	c = rayCluster()
	c.Status = nil
	_, err = New(c, nil)
	assert.Error(t, err)

	_, err = New(rayCluster(), nil)
	assert.NoError(t, err)
}

func TestRayStatusMapping(t *testing.T) {
	three := 3
	zero := 0
	endMs := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC).UnixMilli()

	tests := []struct {
		name    string
		details dashboard.JobDetails
		timeout *int
		want    Status
	}{
		{"pending", dashboard.JobDetails{Status: "PENDING"}, nil, Status{Phase: v1.JobPhasePENDING}},
		{"running", dashboard.JobDetails{Status: "RUNNING"}, nil, Status{Phase: v1.JobPhaseRUNNING}},
		{"running within the timeout", dashboard.JobDetails{Status: "RUNNING"}, ptr.To(3600), Status{Phase: v1.JobPhaseRUNNING}},
		{"running past the timeout", dashboard.JobDetails{Status: "RUNNING"}, ptr.To(10),
			Status{Phase: v1.JobPhaseRUNNING, DeadlineExceeded: true, ErrorMessage: "the job exceeded its timeout of 10 seconds"}},
		{"succeeded", dashboard.JobDetails{Status: "SUCCEEDED", DriverExitCode: &zero, EndTime: endMs}, nil,
			Status{Phase: v1.JobPhaseSUCCEEDED, ExitCode: &zero, CompletionTime: "2026-11-28T10:00:00Z"}},
		{"exit code", dashboard.JobDetails{Status: "FAILED", ErrorType: dashboard.JobErrorTypeCommandError, DriverExitCode: &three, Message: "failed with exit code 3\nboom"}, nil,
			Status{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonExitCode, ExitCode: &three, ErrorMessage: "boom"}},
		{"exit code log tail", dashboard.JobDetails{Status: "FAILED", ErrorType: dashboard.JobErrorTypeCommandError, DriverExitCode: &three,
			Message: "Job failed due to an application error, last available logs:\nstep 1\nTraceback\nendpoint unreachable\n\n"}, nil,
			Status{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonExitCode, ExitCode: &three, ErrorMessage: "endpoint unreachable"}},
		{"exit code long line", dashboard.JobDetails{Status: "FAILED", ErrorType: dashboard.JobErrorTypeCommandError, DriverExitCode: &three,
			Message: "x\n" + strings.Repeat("é", 400)}, nil,
			Status{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonExitCode, ExitCode: &three, ErrorMessage: strings.Repeat("é", 300) + "..."}},
		{"runtime env", dashboard.JobDetails{Status: "FAILED", ErrorType: "RUNTIME_ENV_SETUP_FAILURE", Message: "pull failed"}, nil,
			Status{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonRuntimeSetup, ErrorMessage: "pull failed"}},
		{"start error", dashboard.JobDetails{Status: "FAILED", ErrorType: "JOB_ENTRYPOINT_COMMAND_START_ERROR", Message: "x"}, nil,
			Status{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonRuntimeSetup, ErrorMessage: "x"}},
		{"stopped after the timeout, also after a controller restart", dashboard.JobDetails{Status: "STOPPED"}, ptr.To(10),
			Status{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonTimeout, ErrorMessage: "the job exceeded its timeout of 10 seconds"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, svc := newTestRay(nil)
			svc.On("GetJob", "job-42").Return(&tt.details, nil)

			job := testJob()
			job.Spec.TimeoutSeconds = tt.timeout
			job.Status = &v1.JobStatus{StartTime: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)}

			got, err := r.GetStatus(context.Background(), job)
			require.NoError(t, err)
			assert.Equal(t, tt.want, *got)
			assert.Empty(t, got.StartTime)
		})
	}
}

func TestRayStoppedAttribution(t *testing.T) {
	ago := func(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }

	tests := []struct {
		name    string
		timeout *int
		start   string
		want    string
	}{
		{"stopped after the timeout", ptr.To(10), ago(30 * time.Second), v1.JobReasonTimeout},
		{"stopped before the timeout", ptr.To(60), ago(5 * time.Second), v1.JobReasonRuntimeSetup},
		{"stopped without a timeout", nil, ago(30 * time.Second), v1.JobReasonRuntimeSetup},
		{"stopped without a start time", ptr.To(10), "", v1.JobReasonRuntimeSetup},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, svc := newTestRay(nil)
			svc.On("GetJob", mock.Anything).Return(&dashboard.JobDetails{Status: "STOPPED"}, nil)

			job := testJob()
			job.Spec.TimeoutSeconds = tt.timeout
			job.Status = &v1.JobStatus{Phase: v1.JobPhaseRUNNING, StartTime: tt.start}

			got, err := r.GetStatus(context.Background(), job)
			require.NoError(t, err)
			assert.Equal(t, v1.JobPhaseFAILED, got.Phase)
			assert.Equal(t, tt.want, got.Reason)

			if tt.want == v1.JobReasonRuntimeSetup {
				assert.Equal(t, "stopped outside the control plane", got.ErrorMessage)
			}
		})
	}
}

func TestRayStatusTruncatesLongMessage(t *testing.T) {
	long := ""
	for i := 0; i < 1000; i++ {
		long += "日志行\n"
	}

	r, svc := newTestRay(nil)
	svc.On("GetJob", mock.Anything).Return(&dashboard.JobDetails{Status: "FAILED", Message: long}, nil)

	got, err := r.GetStatus(context.Background(), testJob())
	require.NoError(t, err)
	assert.LessOrEqual(t, len(got.ErrorMessage), maxErrorMessageBytes+3)
	assert.Contains(t, got.ErrorMessage, "...")
	assert.True(t, len([]rune(got.ErrorMessage)) > 100)
}

func TestRayGetStatusNotFoundAndTransient(t *testing.T) {
	r, svc := newTestRay(nil)
	svc.On("GetJob", "job-42").Return(nil, reqErr(404, "Job does not exist")).Once()

	_, err := r.GetStatus(context.Background(), testJob())
	assert.ErrorIs(t, err, ErrNotFound)

	svc.On("GetJob", "job-42").Return(nil, errors.New("connection refused")).Once()

	_, err = r.GetStatus(context.Background(), testJob())
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNotFound)
}

func TestRayUsesStoredRuntimeRef(t *testing.T) {
	r, svc := newTestRay(nil)
	job := testJob()
	job.Status = &v1.JobStatus{Phase: v1.JobPhaseRUNNING, RuntimeRef: "stored-ref"}
	svc.On("GetJob", "stored-ref").Return(&dashboard.JobDetails{Status: "RUNNING"}, nil).Once()

	got, err := r.GetStatus(context.Background(), job)
	require.NoError(t, err)
	assert.Equal(t, v1.JobPhaseRUNNING, got.Phase)
}

func TestRayStop(t *testing.T) {
	running := &dashboard.JobDetails{Status: "RUNNING"}
	pending := &dashboard.JobDetails{Status: "PENDING"}
	stopped := &dashboard.JobDetails{Status: "STOPPED"}

	t.Run("running job confirmed stopped", func(t *testing.T) {
		r, svc := newTestRay(nil)
		svc.On("GetJob", mock.Anything).Return(running, nil).Once()
		svc.On("StopJob", "job-42").Return(nil).Once()
		svc.On("GetJob", mock.Anything).Return(stopped, nil).Once()
		assert.NoError(t, r.Stop(context.Background(), testJob()))
	})

	t.Run("pending job is done once Ray accepts the stop", func(t *testing.T) {
		r, svc := newTestRay(nil)
		svc.On("GetJob", mock.Anything).Return(pending, nil)
		svc.On("StopJob", mock.Anything).Return(nil).Once()
		assert.NoError(t, r.Stop(context.Background(), testJob()))
	})

	t.Run("running job that is not yet terminal keeps stopping", func(t *testing.T) {
		r, svc := newTestRay(nil)
		svc.On("GetJob", mock.Anything).Return(running, nil)
		svc.On("StopJob", mock.Anything).Return(nil)
		assert.ErrorIs(t, r.Stop(context.Background(), testJob()), ErrStopping)
	})

	t.Run("terminal job is not stopped again", func(t *testing.T) {
		r, svc := newTestRay(nil)
		svc.On("GetJob", mock.Anything).Return(&dashboard.JobDetails{Status: "SUCCEEDED"}, nil)
		assert.NoError(t, r.Stop(context.Background(), testJob()))
		svc.AssertNotCalled(t, "StopJob", mock.Anything)
	})

	t.Run("missing job", func(t *testing.T) {
		r, svc := newTestRay(nil)
		svc.On("GetJob", mock.Anything).Return(nil, reqErr(404, ""))
		assert.NoError(t, r.Stop(context.Background(), testJob()))
	})

	t.Run("stop error is transient", func(t *testing.T) {
		r, svc := newTestRay(nil)
		svc.On("GetJob", mock.Anything).Return(running, nil)
		svc.On("StopJob", mock.Anything).Return(reqErr(500, "x"))

		err := r.Stop(context.Background(), testJob())
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrStopping)
	})
}

func TestRayCleanup(t *testing.T) {
	t.Run("terminal job is deleted", func(t *testing.T) {
		r, svc := newTestRay(nil)
		svc.On("GetJob", mock.Anything).Return(&dashboard.JobDetails{Status: "FAILED"}, nil)
		svc.On("DeleteJob", "job-42").Return(nil)
		assert.NoError(t, r.Cleanup(context.Background(), testJob()))
	})

	t.Run("pending job is not deleted before Ray ends it", func(t *testing.T) {
		r, svc := newTestRay(nil)
		svc.On("GetJob", mock.Anything).Return(&dashboard.JobDetails{Status: "PENDING"}, nil)
		svc.On("StopJob", mock.Anything).Return(nil)
		assert.ErrorIs(t, r.Cleanup(context.Background(), testJob()), ErrStopping)
		svc.AssertNotCalled(t, "DeleteJob", mock.Anything)
	})

	t.Run("already gone", func(t *testing.T) {
		r, svc := newTestRay(nil)
		svc.On("GetJob", mock.Anything).Return(&dashboard.JobDetails{Status: "FAILED"}, nil)
		svc.On("DeleteJob", mock.Anything).Return(reqErr(404, ""))
		assert.NoError(t, r.Cleanup(context.Background(), testJob()))
	})
}

// Ray's start_time is only a fallback for jobs that finished between two syncs.
func TestRayStartTimeFallback(t *testing.T) {
	startMs := time.Date(2026, 11, 28, 9, 59, 0, 0, time.UTC).UnixMilli()

	for status, want := range map[string]string{"SUCCEEDED": "2026-11-28T09:59:00Z", "RUNNING": ""} {
		t.Run(status, func(t *testing.T) {
			got := statusFromRay(&dashboard.JobDetails{Status: status, StartTime: startMs}, testJob())
			assert.Equal(t, want, got.StartTime)
		})
	}
}

func TestLastLines(t *testing.T) {
	assert.Equal(t, "b\nc\n", lastLines("a\nb\nc\n", 2))
	assert.Equal(t, "b\nc", lastLines("a\nb\nc", 2))
	assert.Equal(t, "a\nb\nc\n", lastLines("a\nb\nc\n", 5))
	assert.Equal(t, "", lastLines("a\nb\n", 0))
	assert.Equal(t, "", lastLines("", 3))
}

func TestRayLogs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/jobs/job-42/logs" {
			http.Error(w, "Job does not exist", http.StatusNotFound)
			return
		}

		_, _ = w.Write([]byte(`{"logs":"one\ntwo\nthree\n"}`))
	}))
	defer srv.Close()

	r := newRay(dashboard.NewDashboardService(srv.URL), rayCluster(), nil)

	rc, err := r.Logs(context.Background(), testJob(), LogOptions{})
	require.NoError(t, err)
	got, _ := io.ReadAll(rc)
	assert.Equal(t, "one\ntwo\nthree\n", string(got))

	rc, err = r.Logs(context.Background(), testJob(), LogOptions{TailLines: ptr.To(int64(1))})
	require.NoError(t, err)
	got, _ = io.ReadAll(rc)
	assert.Equal(t, "three\n", string(got))

	other := testJob()
	other.ID = 7
	_, err = r.Logs(context.Background(), other, LogOptions{})
	assert.ErrorIs(t, err, ErrNotFound)
}
