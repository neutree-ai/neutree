package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClient_SubmitJobSendsRequest(t *testing.T) {
	var body map[string]interface{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/jobs/", r.URL.Path)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = w.Write([]byte(`{"job_id":"j1","submission_id":"j1"}`))
	}))
	defer srv.Close()

	c := &Client{dashboardURL: srv.URL, client: &http.Client{}}
	err := c.SubmitJob(JobSubmitRequest{
		Entrypoint: "echo ok", SubmissionID: "j1", EntrypointNumGPUs: 1,
		RuntimeEnv: map[string]interface{}{"env_vars": map[string]string{"A": "1"}},
	})

	require.NoError(t, err)
	assert.Equal(t, "j1", body["submission_id"])
	assert.Equal(t, "echo ok", body["entrypoint"])
	assert.EqualValues(t, 1, body["entrypoint_num_gpus"])
	assert.NotContains(t, body, "entrypoint_num_cpus")
}

func TestClient_SubmitJobKeepsErrorBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("ValueError: Job with submission_id j1 already exists."))
	}))
	defer srv.Close()

	c := &Client{dashboardURL: srv.URL, client: &http.Client{}}
	err := c.SubmitJob(JobSubmitRequest{SubmissionID: "j1"})

	var reqErr *RequestError

	require.True(t, errors.As(err, &reqErr))
	assert.Equal(t, http.StatusInternalServerError, reqErr.StatusCode)
	assert.Contains(t, reqErr.Body, "already exists")
}

func TestClient_GetJob(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs/j1":
			_, _ = w.Write([]byte(`{"submission_id":"j1","status":"FAILED","error_type":"JOB_ENTRYPOINT_COMMAND_ERROR","driver_exit_code":3,"end_time":1795860872901,"message":"m"}`))
		default:
			http.Error(w, "Job does not exist", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{dashboardURL: srv.URL, client: &http.Client{}}

	got, err := c.GetJob("j1")
	require.NoError(t, err)
	assert.Equal(t, JobStatusFailed, got.Status)
	assert.Equal(t, 3, *got.DriverExitCode)
	assert.True(t, got.IsTerminal())

	_, err = c.GetJob("missing")

	var reqErr *RequestError

	require.True(t, errors.As(err, &reqErr))
	assert.Equal(t, http.StatusNotFound, reqErr.StatusCode)
}

func TestClient_StopAndDeleteJob(t *testing.T) {
	var calls []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"stopped":true}`))
	}))
	defer srv.Close()

	c := &Client{dashboardURL: srv.URL, client: &http.Client{}}

	require.NoError(t, c.StopJob("j1"))
	require.NoError(t, c.DeleteJob("j1"))
	assert.Equal(t, []string{"POST /api/jobs/j1/stop", "DELETE /api/jobs/j1"}, calls)
}

func TestClient_GetJobLogs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)

		switch r.URL.Path {
		case "/api/jobs/j1/logs":
			_, _ = w.Write([]byte(`{"logs":"line1\nline2\n"}`))
		default:
			http.Error(w, "Job does not exist", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{dashboardURL: srv.URL, client: &http.Client{}}

	got, err := c.GetJobLogs(context.Background(), "j1")
	require.NoError(t, err)
	assert.Equal(t, "line1\nline2\n", got)

	_, err = c.GetJobLogs(context.Background(), "missing")

	var reqErr *RequestError

	require.True(t, errors.As(err, &reqErr))
	assert.Equal(t, http.StatusNotFound, reqErr.StatusCode)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = c.GetJobLogs(ctx, "j1")
	assert.ErrorIs(t, err, context.Canceled)
}
