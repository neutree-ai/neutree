package logs

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/jobrunner"
	"github.com/neutree-ai/neutree/pkg/storage/mocks"
)

type fakeLogRunner struct {
	jobrunner.Runner
	logs string
	err  error
	opts jobrunner.LogOptions
}

func (f *fakeLogRunner) Logs(_ context.Context, _ *v1.Job, opts jobrunner.LogOptions) (io.ReadCloser, error) {
	f.opts = opts
	if f.err != nil {
		return nil, f.err
	}

	return io.NopCloser(strings.NewReader(f.logs)), nil
}

func useFakeRunner(t *testing.T, r jobrunner.Runner) {
	t.Helper()

	orig := newJobRunner
	newJobRunner = func(*v1.Cluster) (jobrunner.Runner, error) { return r, nil }

	t.Cleanup(func() { newJobRunner = orig })
}

func runningJob() v1.Job {
	return v1.Job{
		ID:       42,
		Metadata: &v1.Metadata{Name: "hello", Workspace: "default"},
		Spec:     &v1.JobSpec{Cluster: "k8s"},
		Status:   &v1.JobStatus{Phase: v1.JobPhaseRUNNING, RuntimeRef: "job-42"},
	}
}

func serveJobLogs(t *testing.T, store *mocks.MockStorage, query string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/jobs/default/hello/logs"+query, nil)
	c.Params = []gin.Param{{Key: "workspace", Value: "default"}, {Key: "name", Value: "hello"}}

	handleGetJobLogs(&Dependencies{Storage: store})(c)

	return w
}

func errorOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()

	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))

	return body["error"]
}

func TestJobLogs_Success(t *testing.T) {
	store := mocks.NewMockStorage(t)
	store.On("ListJob", mock.Anything).Return([]v1.Job{runningJob()}, nil)
	store.On("ListCluster", mock.Anything).Return([]v1.Cluster{{Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType}}}, nil)

	r := &fakeLogRunner{logs: "hello world\n"}
	useFakeRunner(t, r)

	w := serveJobLogs(t, store, "?tail_lines=20")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "hello world\n", w.Body.String())
	assert.Contains(t, w.Header().Get("Content-Type"), "text/plain")
	require.NotNil(t, r.opts.TailLines)
	assert.Equal(t, int64(20), *r.opts.TailLines)
}

func TestJobLogs_NoTailReadsAll(t *testing.T) {
	store := mocks.NewMockStorage(t)
	store.On("ListJob", mock.Anything).Return([]v1.Job{runningJob()}, nil)
	store.On("ListCluster", mock.Anything).Return([]v1.Cluster{{Spec: &v1.ClusterSpec{Type: v1.SSHClusterType}}}, nil)

	r := &fakeLogRunner{logs: "all"}
	useFakeRunner(t, r)

	w := serveJobLogs(t, store, "")

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Nil(t, r.opts.TailLines)
}

func TestJobLogs_InvalidTailLines(t *testing.T) {
	for _, q := range []string{"?tail_lines=abc", "?tail_lines=0", "?tail_lines=-3"} {
		t.Run(q, func(t *testing.T) {
			w := serveJobLogs(t, mocks.NewMockStorage(t), q)

			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Contains(t, errorOf(t, w), "tail_lines")
		})
	}
}

func TestJobLogs_JobNotFound(t *testing.T) {
	store := mocks.NewMockStorage(t)
	store.On("ListJob", mock.Anything).Return([]v1.Job{}, nil)

	w := serveJobLogs(t, store, "")

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "job not found", errorOf(t, w))
}

func TestJobLogs_NotSubmittedYet(t *testing.T) {
	job := runningJob()
	job.Status = &v1.JobStatus{Phase: v1.JobPhasePENDING}

	store := mocks.NewMockStorage(t)
	store.On("ListJob", mock.Anything).Return([]v1.Job{job}, nil)

	w := serveJobLogs(t, store, "")

	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, errorOf(t, w), "not been submitted")
	store.AssertNotCalled(t, "ListCluster", mock.Anything)
}

func TestJobLogs_PendingWithRuntimeRef(t *testing.T) {
	job := runningJob()
	job.Status.Phase = v1.JobPhasePENDING

	store := mocks.NewMockStorage(t)
	store.On("ListJob", mock.Anything).Return([]v1.Job{job}, nil)
	store.On("ListCluster", mock.Anything).Return([]v1.Cluster{{Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType}}}, nil)

	r := &fakeLogRunner{logs: "should not be read"}
	useFakeRunner(t, r)

	w := serveJobLogs(t, store, "")

	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, errorOf(t, w), "pending")
	assert.Empty(t, r.opts)
}

func TestJobLogs_RunnerErrors(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		msg    string
	}{
		{name: "runtime gone", err: jobrunner.ErrNotFound, status: http.StatusNotFound, msg: "no longer available"},
		{name: "container not started", err: apierrors.NewBadRequest("container \"job\" is waiting to start"),
			status: http.StatusConflict, msg: "waiting to start"},
		{name: "other", err: io.ErrUnexpectedEOF, status: http.StatusInternalServerError, msg: "unexpected EOF"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := mocks.NewMockStorage(t)
			store.On("ListJob", mock.Anything).Return([]v1.Job{runningJob()}, nil)
			store.On("ListCluster", mock.Anything).Return([]v1.Cluster{{Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType}}}, nil)
			useFakeRunner(t, &fakeLogRunner{err: tt.err})

			w := serveJobLogs(t, store, "")

			assert.Equal(t, tt.status, w.Code)
			assert.Contains(t, errorOf(t, w), tt.msg)
		})
	}
}

func TestJobLogRoutes_RequiresReadPermission(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := mocks.NewMockStorage(t)
	store.On("CallDatabaseFunction", "has_permission", map[string]interface{}{
		"user_uuid": "user-123", "required_permission": "job:read", "workspace": "other-workspace",
	}, mock.Anything).Return(nil).Once()

	identity := func(c *gin.Context) { c.Set("user_id", "user-123") }
	router := gin.New()
	RegisterJobLogsRoutes(router.Group("/api/v1"), []gin.HandlerFunc{identity}, &Dependencies{Storage: store})

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/other-workspace/hello/logs", nil))

	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	store.AssertNotCalled(t, "ListJob", mock.Anything)
}
