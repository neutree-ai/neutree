package dashboard

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"

	"github.com/pkg/errors"
)

// Ray job statuses as reported by the Jobs API.
const (
	JobStatusPending   = "PENDING"
	JobStatusRunning   = "RUNNING"
	JobStatusSucceeded = "SUCCEEDED"
	JobStatusFailed    = "FAILED"
	JobStatusStopped   = "STOPPED"

	JobErrorTypeCommandError = "JOB_ENTRYPOINT_COMMAND_ERROR"
)

// JobSubmitRequest is the body of POST /api/jobs/.
type JobSubmitRequest struct {
	Entrypoint          string                 `json:"entrypoint"`
	SubmissionID        string                 `json:"submission_id"`
	RuntimeEnv          map[string]interface{} `json:"runtime_env,omitempty"`
	EntrypointNumCPUs   float64                `json:"entrypoint_num_cpus,omitempty"`
	EntrypointNumGPUs   float64                `json:"entrypoint_num_gpus,omitempty"`
	EntrypointMemory    int64                  `json:"entrypoint_memory,omitempty"`
	EntrypointResources map[string]float64     `json:"entrypoint_resources,omitempty"`
}

// JobDetails is the subset of the Ray job record that Neutree reads.
type JobDetails struct {
	SubmissionID   string `json:"submission_id"`
	Status         string `json:"status"`
	Message        string `json:"message"`
	ErrorType      string `json:"error_type"`
	StartTime      int64  `json:"start_time"` // milliseconds; the submission time
	EndTime        int64  `json:"end_time"`   // milliseconds; 0 until terminal
	DriverExitCode *int   `json:"driver_exit_code"`
}

func (j *JobDetails) IsTerminal() bool {
	switch j.Status {
	case JobStatusSucceeded, JobStatusFailed, JobStatusStopped:
		return true
	default:
		return false
	}
}

func jobPath(submissionID string) string {
	return "/api/jobs/" + url.PathEscape(submissionID)
}

func (c *Client) SubmitJob(req JobSubmitRequest) error {
	if err := c.doRequest(http.MethodPost, "/api/jobs/", &req, nil); err != nil {
		return errors.Wrapf(err, "failed to submit job %s", req.SubmissionID)
	}

	return nil
}

// GetJob returns a *RequestError with status 404 if the job is unknown.
func (c *Client) GetJob(submissionID string) (*JobDetails, error) {
	var out JobDetails
	if err := c.doRequest(http.MethodGet, jobPath(submissionID), nil, &out); err != nil {
		return nil, errors.Wrapf(err, "failed to get job %s", submissionID)
	}

	return &out, nil
}

func (c *Client) StopJob(submissionID string) error {
	if err := c.doRequest(http.MethodPost, jobPath(submissionID)+"/stop", nil, nil); err != nil {
		return errors.Wrapf(err, "failed to stop job %s", submissionID)
	}

	return nil
}

// DeleteJob fails with 500 while the job is not terminal.
func (c *Client) DeleteJob(submissionID string) error {
	if err := c.doRequest(http.MethodDelete, jobPath(submissionID), nil, nil); err != nil {
		return errors.Wrapf(err, "failed to delete job %s", submissionID)
	}

	return nil
}

type jobLogsResponse struct {
	Logs string `json:"logs"`
}

// GetJobLogs returns the whole driver output; Ray has no tail parameter.
// It returns a *RequestError with status 404 if the job is unknown.
func (c *Client) GetJobLogs(ctx context.Context, submissionID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.dashboardURL+jobPath(submissionID)+"/logs", nil)
	if err != nil {
		return "", err
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return "", errors.Wrapf(err, "failed to get logs of job %s", submissionID)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

		return "", errors.Wrapf(&RequestError{StatusCode: resp.StatusCode, Status: resp.Status, Body: string(errBody)},
			"failed to get logs of job %s", submissionID)
	}

	var out jobLogsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", errors.Wrapf(err, "failed to decode logs of job %s", submissionID)
	}

	return out.Logs, nil
}
