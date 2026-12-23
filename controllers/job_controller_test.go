package controllers

import (
	"context"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/jobrunner"
	"github.com/neutree-ai/neutree/pkg/scheme"
	"github.com/neutree-ai/neutree/pkg/storage"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

type fakeRunner struct {
	submitErr  error
	statusErr  error
	stopErr    error
	cleanupErr error
	status     *jobrunner.Status

	submitted, stopped, cleaned int
	submittedEnv                map[string]string
}

func (f *fakeRunner) Submit(_ context.Context, job *v1.Job, env map[string]string) (string, error) {
	f.submitted++
	f.submittedEnv = env

	return jobrunner.RuntimeName(job), f.submitErr
}

func (f *fakeRunner) GetStatus(context.Context, *v1.Job) (*jobrunner.Status, error) {
	return f.status, f.statusErr
}

func (f *fakeRunner) Stop(context.Context, *v1.Job) error    { f.stopped++; return f.stopErr }
func (f *fakeRunner) Cleanup(context.Context, *v1.Job) error { f.cleaned++; return f.cleanupErr }

func (f *fakeRunner) Logs(context.Context, *v1.Job, jobrunner.LogOptions) (io.ReadCloser, error) {
	return nil, jobrunner.ErrNotFound
}

func newJobTestController(s *storagemocks.MockStorage, r jobrunner.Runner, runnerErr error) *JobController {
	c, _ := NewJobController(&JobControllerOption{Storage: s})
	c.newRunner = func(*v1.Cluster) (jobrunner.Runner, error) { return r, runnerErr }

	return c
}

func testJobObj(phase v1.JobPhase) *v1.Job {
	j := &v1.Job{
		ID:       7,
		Metadata: &v1.Metadata{Name: "train", Workspace: "default"},
		Spec:     &v1.JobSpec{Cluster: "k8s", Image: "busybox", Command: []string{"true"}},
	}
	if phase != "" {
		j.Status = &v1.JobStatus{Phase: phase, RuntimeRef: "job-7", StartTime: "2026-11-28T10:00:00Z"}
	}

	return j
}

func expectCluster(s *storagemocks.MockStorage, found bool) {
	var clusters []v1.Cluster
	if found {
		clusters = []v1.Cluster{{Metadata: &v1.Metadata{Name: "k8s", Workspace: "default"}}}
	}

	s.On("ListCluster", mock.Anything).Return(clusters, nil)
}

// newJobStore answers the cluster lookup and accepts status updates.
func newJobStore(clusterFound bool) *storagemocks.MockStorage {
	s := &storagemocks.MockStorage{}
	expectCluster(s, clusterFound)
	s.On("UpdateJob", "7", mock.Anything).Return(nil)

	return s
}

func capturedStatus(t *testing.T, s *storagemocks.MockStorage) *v1.JobStatus {
	t.Helper()

	for _, call := range s.Calls {
		if call.Method == "UpdateJob" {
			return call.Arguments.Get(1).(*v1.Job).Status
		}
	}

	t.Fatal("UpdateJob was not called")

	return nil
}

func TestJobSync_SubmitAndObserve(t *testing.T) {
	zero := 0
	tests := []struct {
		name   string
		status *jobrunner.Status
		check  func(t *testing.T, st *v1.JobStatus)
	}{
		{
			name:   "pending with reason",
			status: &jobrunner.Status{Phase: v1.JobPhasePENDING, ErrorMessage: "ImagePullBackOff: x"},
			check: func(t *testing.T, st *v1.JobStatus) {
				assert.Equal(t, v1.JobPhasePENDING, st.Phase)
				assert.Equal(t, "ImagePullBackOff: x", st.ErrorMessage)
			},
		},
		{
			name:   "succeeded",
			status: &jobrunner.Status{Phase: v1.JobPhaseSUCCEEDED, ExitCode: &zero, StartTime: "t0", CompletionTime: "t1"},
			check: func(t *testing.T, st *v1.JobStatus) {
				assert.Equal(t, v1.JobPhaseSUCCEEDED, st.Phase)
				assert.Equal(t, 0, *st.ExitCode)
				assert.Equal(t, "t1", st.CompletionTime)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newJobStore(true)

			r := &fakeRunner{status: tt.status}
			require.NoError(t, newJobTestController(s, r, nil).sync(testJobObj("")))

			assert.Equal(t, 1, r.submitted)

			st := capturedStatus(t, s)
			assert.Equal(t, "job-7", st.RuntimeRef)
			assert.NotEmpty(t, st.LastTransitionTime)
			tt.check(t, st)
		})
	}
}

func TestJobSync_SubmitSetsArtifactEnv(t *testing.T) {
	s := newJobStore(true)

	r := &fakeRunner{status: &jobrunner.Status{Phase: v1.JobPhasePENDING}}
	c, _ := NewJobController(&JobControllerOption{Storage: s, JwtSecret: "secret", APIExternalURL: "https://cp.example.com/"})
	c.newRunner = func(*v1.Cluster) (jobrunner.Runner, error) { return r, nil }

	job := testJobObj("")
	job.Spec.TimeoutSeconds = ptr.To(600)
	require.NoError(t, c.sync(job))

	assert.Equal(t, "https://cp.example.com/api/v1/jobs/default/train/artifacts", r.submittedEnv["CONTROL_PLANE_ARTIFACT_URL"])

	claims, err := auth.VerifyJobArtifactToken("secret", r.submittedEnv["CONTROL_PLANE_ARTIFACT_TOKEN"])
	require.NoError(t, err)
	assert.Equal(t, 7, claims.JobID)
	assert.Equal(t, "default", claims.Workspace)
	assert.WithinDuration(t, time.Now().Add(7*24*time.Hour), claims.ExpiresAt.Time, time.Minute)

	assert.Nil(t, job.Spec.Env, "the token must not be written to the job spec")
	assert.Empty(t, capturedStatus(t, s).ErrorMessage)
}

func TestJobSync_ArtifactTokenFixedTTL(t *testing.T) {
	c, _ := NewJobController(&JobControllerOption{JwtSecret: "secret", APIExternalURL: "http://api:3000"})

	for _, timeout := range []*int{nil, ptr.To(60), ptr.To(30 * 24 * 3600)} {
		job := testJobObj("")
		job.Spec.TimeoutSeconds = timeout

		env, err := c.artifactEnv(job)
		require.NoError(t, err)

		claims, err := auth.VerifyJobArtifactToken("secret", env["CONTROL_PLANE_ARTIFACT_TOKEN"])
		require.NoError(t, err)
		assert.WithinDuration(t, time.Now().Add(7*24*time.Hour), claims.ExpiresAt.Time, time.Minute)
	}
}

func TestJobSync_NoArtifactEnvWithoutAPIURL(t *testing.T) {
	c, _ := NewJobController(&JobControllerOption{JwtSecret: "secret"})

	env, err := c.artifactEnv(testJobObj(""))
	require.NoError(t, err)
	assert.Nil(t, env)
}

func TestJobSync_KeepsStartTimeAndSkipsSubmit(t *testing.T) {
	s := newJobStore(true)

	r := &fakeRunner{status: &jobrunner.Status{Phase: v1.JobPhaseFAILED, Reason: v1.JobReasonExitCode,
		ExitCode: ptr.To(3), ErrorMessage: "boom"}}
	require.NoError(t, newJobTestController(s, r, nil).sync(testJobObj(v1.JobPhaseRUNNING)))

	assert.Equal(t, 0, r.submitted)

	st := capturedStatus(t, s)
	assert.Equal(t, v1.JobPhaseFAILED, st.Phase)
	assert.Equal(t, 3, *st.ExitCode)
	assert.Equal(t, "2026-11-28T10:00:00Z", st.StartTime)
	assert.NotEmpty(t, st.CompletionTime)
}

func TestJobSync_StartTimeDoesNotFlicker(t *testing.T) {
	s := &storagemocks.MockStorage{}
	expectCluster(s, true)

	r := &fakeRunner{status: &jobrunner.Status{Phase: v1.JobPhaseRUNNING, StartTime: "2026-11-28T10:00:07Z"}}
	require.NoError(t, newJobTestController(s, r, nil).sync(testJobObj(v1.JobPhaseRUNNING)))

	s.AssertNotCalled(t, "UpdateJob", mock.Anything, mock.Anything)
}

func TestJobSync_UnchangedStatusIsNotWritten(t *testing.T) {
	s := &storagemocks.MockStorage{}
	expectCluster(s, true)

	r := &fakeRunner{status: &jobrunner.Status{Phase: v1.JobPhaseRUNNING, StartTime: "2026-11-28T10:00:00Z"}}
	require.NoError(t, newJobTestController(s, r, nil).sync(testJobObj(v1.JobPhaseRUNNING)))

	s.AssertNotCalled(t, "UpdateJob", mock.Anything, mock.Anything)
}

func TestJobSync_TerminalIsFinal(t *testing.T) {
	s := &storagemocks.MockStorage{}
	r := &fakeRunner{statusErr: jobrunner.ErrNotFound}

	j := testJobObj(v1.JobPhaseSUCCEEDED)
	j.Spec.Cancel = true
	require.NoError(t, newJobTestController(s, r, nil).sync(j))

	assert.Zero(t, r.stopped)
	s.AssertNotCalled(t, "UpdateJob", mock.Anything, mock.Anything)
}

func TestJobSync_RuntimeObjectDisappeared(t *testing.T) {
	s := newJobStore(true)

	r := &fakeRunner{statusErr: jobrunner.ErrNotFound}
	require.NoError(t, newJobTestController(s, r, nil).sync(testJobObj(v1.JobPhaseRUNNING)))

	st := capturedStatus(t, s)
	assert.Equal(t, v1.JobPhaseFAILED, st.Phase)
	assert.Equal(t, v1.JobReasonRuntimeSetup, st.Reason)
}

func TestJobSync_InvalidInput(t *testing.T) {
	t.Run("unsupported cluster type", func(t *testing.T) {
		s := newJobStore(true)

		err := newJobTestController(s, nil, errors.Wrap(jobrunner.ErrInvalidInput, "not supported")).sync(testJobObj(""))
		require.NoError(t, err)

		st := capturedStatus(t, s)
		assert.Equal(t, v1.JobPhaseFAILED, st.Phase)
		assert.Equal(t, v1.JobReasonInvalidInput, st.Reason)
		assert.Empty(t, st.RuntimeRef)
	})

	t.Run("submit rejects input", func(t *testing.T) {
		s := newJobStore(true)

		r := &fakeRunner{submitErr: errors.Wrap(jobrunner.ErrInvalidInput, "bad quantity")}
		require.NoError(t, newJobTestController(s, r, nil).sync(testJobObj("")))

		assert.Equal(t, v1.JobReasonInvalidInput, capturedStatus(t, s).Reason)
	})

	t.Run("cluster missing", func(t *testing.T) {
		s := newJobStore(false)

		require.NoError(t, newJobTestController(s, nil, nil).sync(testJobObj("")))

		assert.Equal(t, v1.JobReasonInvalidInput, capturedStatus(t, s).Reason)
	})
}

func TestJobSync_TransientErrorRetriesWithoutFailing(t *testing.T) {
	s := newJobStore(true)

	r := &fakeRunner{submitErr: errors.New("connection refused")}
	err := newJobTestController(s, r, nil).sync(testJobObj(""))
	require.Error(t, err)

	st := capturedStatus(t, s)
	assert.Equal(t, v1.JobPhasePENDING, st.Phase)
	assert.Contains(t, st.ErrorMessage, "connection refused")
	assert.Empty(t, st.RuntimeRef)
}

func TestJobSync_Cancel(t *testing.T) {
	s := newJobStore(true)

	r := &fakeRunner{}
	j := testJobObj(v1.JobPhaseRUNNING)
	j.Spec.Cancel = true
	require.NoError(t, newJobTestController(s, r, nil).sync(j))

	assert.Equal(t, 1, r.stopped)

	st := capturedStatus(t, s)
	assert.Equal(t, v1.JobPhaseCANCELLED, st.Phase)
	assert.Equal(t, v1.JobReasonCancelled, st.Reason)
	assert.Equal(t, "job-7", st.RuntimeRef)
	assert.NotEmpty(t, st.CompletionTime)
}

func TestJobSync_CancelWithoutCluster(t *testing.T) {
	s := newJobStore(false)

	j := testJobObj(v1.JobPhasePENDING)
	j.Spec.Cancel = true
	require.NoError(t, newJobTestController(s, nil, nil).sync(j))

	assert.Equal(t, v1.JobPhaseCANCELLED, capturedStatus(t, s).Phase)
}

func deletingJob(phase v1.JobPhase) *v1.Job {
	j := testJobObj(phase)
	j.Metadata.DeletionTimestamp = "2026-11-28T10:00:00Z"

	return j
}

func TestJobDeletion(t *testing.T) {
	t.Run("cleans up then marks deleted", func(t *testing.T) {
		s := newJobStore(true)

		r := &fakeRunner{}
		require.NoError(t, newJobTestController(s, r, nil).sync(deletingJob(v1.JobPhaseSUCCEEDED)))

		assert.Equal(t, 1, r.cleaned)

		st := capturedStatus(t, s)
		assert.Equal(t, v1.JobPhaseDELETED, st.Phase)
		assert.Equal(t, "job-7", st.RuntimeRef)
	})

	t.Run("cluster already gone does not block", func(t *testing.T) {
		s := newJobStore(false)

		require.NoError(t, newJobTestController(s, nil, nil).sync(deletingJob(v1.JobPhaseFAILED)))

		assert.Equal(t, v1.JobPhaseDELETED, capturedStatus(t, s).Phase)
	})

	t.Run("unsupported cluster type does not block", func(t *testing.T) {
		s := newJobStore(true)

		err := newJobTestController(s, nil, errors.Wrap(jobrunner.ErrInvalidInput, "x")).sync(deletingJob(v1.JobPhaseFAILED))
		require.NoError(t, err)
		assert.Equal(t, v1.JobPhaseDELETED, capturedStatus(t, s).Phase)
	})

	t.Run("cleanup error keeps the record", func(t *testing.T) {
		s := &storagemocks.MockStorage{}
		expectCluster(s, true)

		err := newJobTestController(s, nil, errors.New("api down")).sync(deletingJob(v1.JobPhaseFAILED))
		require.Error(t, err)
		s.AssertNotCalled(t, "UpdateJob", mock.Anything, mock.Anything)
	})

	t.Run("force delete ignores cleanup error", func(t *testing.T) {
		s := newJobStore(true)

		j := deletingJob(v1.JobPhaseFAILED)
		j.Metadata.Annotations = v1.WithForceDeleteAnnotation(nil)
		require.NoError(t, newJobTestController(s, nil, errors.New("api down")).sync(j))
		assert.Equal(t, v1.JobPhaseDELETED, capturedStatus(t, s).Phase)
	})

	t.Run("deleted record is removed", func(t *testing.T) {
		s := &storagemocks.MockStorage{}
		s.On("DeleteJob", strconv.Itoa(7)).Return(nil).Once()

		require.NoError(t, newJobTestController(s, nil, nil).sync(deletingJob(v1.JobPhaseDELETED)))
		s.AssertExpectations(t)
	})

	t.Run("deleted record already removed", func(t *testing.T) {
		s := &storagemocks.MockStorage{}
		s.On("DeleteJob", "7").Return(storage.ErrResourceNotFound).Once()

		require.NoError(t, newJobTestController(s, nil, nil).sync(deletingJob(v1.JobPhaseDELETED)))
	})
}

func TestWorkspaceSoftDeletesFinishedJobs(t *testing.T) {
	s := &storagemocks.MockStorage{}
	s.On("ListJob", mock.Anything).Return([]v1.Job{
		{ID: 1, Metadata: &v1.Metadata{Name: "done", Workspace: "ws"}, Status: &v1.JobStatus{Phase: v1.JobPhaseSUCCEEDED}},
		{ID: 2, Metadata: &v1.Metadata{Name: "busy", Workspace: "ws"}, Status: &v1.JobStatus{Phase: v1.JobPhaseRUNNING}},
		{ID: 3, Metadata: &v1.Metadata{Name: "gone", Workspace: "ws", DeletionTimestamp: "x"}, Status: &v1.JobStatus{Phase: v1.JobPhaseFAILED}},
	}, nil)
	s.On("UpdateJob", "1", mock.MatchedBy(func(j *v1.Job) bool {
		return j.Status == nil && j.Metadata != nil && j.Metadata.DeletionTimestamp != "" && j.Metadata.Name == "done"
	})).Return(nil).Once()

	c := newTestWorkspaceController(s, nil)
	require.NoError(t, c.softDeleteFinishedJobs(&v1.Workspace{Metadata: &v1.Metadata{Name: "ws"}}))
	s.AssertExpectations(t)
}

func TestJobSync_DeadlineExceeded(t *testing.T) {
	const message = "the job exceeded its timeout of 10 seconds"

	tests := []struct {
		name        string
		exceeded    bool
		stopErr     error
		wantStops   int
		wantPhase   v1.JobPhase
		wantReason  string
		wantMessage string
	}{
		{"within the limit", false, nil, 0, v1.JobPhaseRUNNING, "", ""},
		{"past the limit", true, nil, 1, v1.JobPhaseFAILED, v1.JobReasonTimeout, message},
		{"stop not confirmed keeps Running", true, jobrunner.ErrStopping, 1, v1.JobPhaseRUNNING, "",
			"timeout reached: job is still stopping"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newJobStore(true)

			r := &fakeRunner{stopErr: tt.stopErr, status: &jobrunner.Status{Phase: v1.JobPhaseRUNNING}}
			if tt.exceeded {
				r.status.DeadlineExceeded = true
				r.status.ErrorMessage = message
			}

			// Without a stored start time every case writes the status.
			job := testJobObj(v1.JobPhaseRUNNING)
			job.Status.StartTime = ""

			require.NoError(t, newJobTestController(s, r, nil).sync(job))
			assert.Equal(t, tt.wantStops, r.stopped)

			st := capturedStatus(t, s)
			assert.Equal(t, tt.wantPhase, st.Phase)
			assert.Equal(t, tt.wantReason, st.Reason)
			assert.Equal(t, tt.wantMessage, st.ErrorMessage)
		})
	}
}

// Without an observation the job may have finished, so the timeout waits.
func TestJobSync_NoTimeoutWithoutObservation(t *testing.T) {
	s := newJobStore(true)

	job := testJobObj(v1.JobPhaseRUNNING)
	job.Spec.TimeoutSeconds = ptr.To(10)

	r := &fakeRunner{statusErr: errors.New("connection refused")}
	require.Error(t, newJobTestController(s, r, nil).sync(job))

	assert.Zero(t, r.stopped)
	assert.Equal(t, v1.JobPhaseRUNNING, capturedStatus(t, s).Phase)
}

func TestJobReaderListsOnlyJobsWithWorkLeft(t *testing.T) {
	job := func(id int, phase v1.JobPhase, deletedAt string) v1.Job {
		return v1.Job{ID: id, Metadata: &v1.Metadata{DeletionTimestamp: deletedAt}, Status: &v1.JobStatus{Phase: phase}}
	}

	sch := scheme.NewScheme()
	require.NoError(t, v1.AddToScheme(sch))

	store := storagemocks.NewMockObjectStorage(t)
	store.On("List", mock.Anything, storage.ListOption{}).Run(func(args mock.Arguments) {
		args.Get(0).(*v1.JobList).Items = []v1.Job{
			{ID: 1},
			job(2, v1.JobPhasePENDING, ""),
			job(3, v1.JobPhaseRUNNING, ""),
			job(4, v1.JobPhaseSUCCEEDED, ""),
			job(5, v1.JobPhaseFAILED, ""),
			job(6, v1.JobPhaseCANCELLED, ""),
			job(7, v1.JobPhaseSUCCEEDED, "2026-11-28T10:00:00Z"),
			job(8, v1.JobPhaseDELETED, "2026-11-28T10:00:00Z"),
		}
	}).Return(nil)

	c := NewController("job", WithObjectReader(NewJobReader(store, sch)))
	require.NoError(t, c.reconcileAll())

	var queued []string

	for c.queue.Len() > 0 {
		id, _ := c.queue.Get()
		queued = append(queued, id.(string))
	}

	assert.ElementsMatch(t, []string{"1", "2", "3", "7", "8"}, queued)
}

// Time spent pending does not count: the clock starts at the first Running.
func TestJobSync_RayStartTimeFromFirstRunning(t *testing.T) {
	s := newJobStore(true)

	j := testJobObj(v1.JobPhasePENDING)
	j.Status.StartTime = ""
	j.Spec.TimeoutSeconds = ptr.To(10)

	r := &fakeRunner{status: &jobrunner.Status{Phase: v1.JobPhaseRUNNING}}
	require.NoError(t, newJobTestController(s, r, nil).sync(j))

	assert.Equal(t, 0, r.stopped)

	st := capturedStatus(t, s)
	assert.Equal(t, v1.JobPhaseRUNNING, st.Phase)
	assert.NotEmpty(t, st.StartTime)
}

// Cancelled is written only once the runtime confirms the stop.
func TestJobSync_CancelWaitsForStop(t *testing.T) {
	s := newJobStore(true)

	r := &fakeRunner{stopErr: jobrunner.ErrStopping}
	j := testJobObj(v1.JobPhaseRUNNING)
	j.Spec.Cancel = true

	// ErrStopping is an expected wait: no error, the resync retries.
	require.NoError(t, newJobTestController(s, r, nil).sync(j))

	st := capturedStatus(t, s)
	assert.Equal(t, v1.JobPhaseRUNNING, st.Phase)
	assert.Contains(t, st.ErrorMessage, "cancelling")
	assert.Empty(t, st.CompletionTime)
}

func TestJobSync_DeleteWaitsForStop(t *testing.T) {
	s := &storagemocks.MockStorage{}
	expectCluster(s, true)

	r := &fakeRunner{cleanupErr: jobrunner.ErrStopping}
	require.NoError(t, newJobTestController(s, r, nil).sync(deletingJob(v1.JobPhaseRUNNING)))
	s.AssertNotCalled(t, "UpdateJob", mock.Anything, mock.Anything)
}

func TestJobSync_StartTimeFromRunner(t *testing.T) {
	const fallback = "2026-11-28T09:59:00Z"

	tests := []struct {
		name     string
		existing string
		want     string
	}{
		{"never observed Running", "", fallback},
		{"already set is kept", "2026-11-28T10:00:00Z", "2026-11-28T10:00:00Z"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newJobStore(true)

			j := testJobObj(v1.JobPhasePENDING)
			j.Status.StartTime = tt.existing

			r := &fakeRunner{status: &jobrunner.Status{Phase: v1.JobPhaseSUCCEEDED, StartTime: fallback}}
			require.NoError(t, newJobTestController(s, r, nil).sync(j))
			assert.Equal(t, tt.want, capturedStatus(t, s).StartTime)
		})
	}
}
