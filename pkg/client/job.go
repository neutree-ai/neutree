package client

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// JobsService handles the job routes that are not PostgREST tables.
type JobsService struct {
	client *Client
}

// NewJobsService creates a new jobs service.
func NewJobsService(client *Client) *JobsService {
	return &JobsService{client: client}
}

// Logs returns the output of a job; the caller closes it. A tailLines of 0
// reads the whole output.
func (s *JobsService) Logs(workspace, name string, tailLines int64) (io.ReadCloser, error) {
	reqURL := fmt.Sprintf("%s/api/v1/jobs/%s/%s/logs", s.client.baseURL, url.PathEscape(workspace), url.PathEscape(name))
	if tailLines > 0 {
		reqURL += "?tail_lines=" + strconv.FormatInt(tailLines, 10)
	}

	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := s.client.do(req)
	if err != nil {
		return nil, err
	}

	if err := expectStatus(resp, http.StatusOK); err != nil {
		resp.Body.Close()
		return nil, err
	}

	return resp.Body, nil
}

// ListArtifacts returns the artifacts a job uploaded, sorted by name.
func (s *JobsService) ListArtifacts(workspace, name string) ([]v1.JobArtifact, error) {
	req, err := http.NewRequest(http.MethodGet, s.artifactsURL(workspace, name), nil)
	if err != nil {
		return nil, err
	}

	resp, err := s.client.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if err := expectStatus(resp, http.StatusOK); err != nil {
		return nil, err
	}

	var artifacts []v1.JobArtifact
	if err := json.NewDecoder(resp.Body).Decode(&artifacts); err != nil {
		return nil, fmt.Errorf("failed to decode artifacts: %w", err)
	}

	return artifacts, nil
}

// DownloadArtifact returns the content of one artifact; the caller closes it.
func (s *JobsService) DownloadArtifact(workspace, name, file string) (io.ReadCloser, error) {
	req, err := http.NewRequest(http.MethodGet, s.artifactsURL(workspace, name)+"/"+url.PathEscape(file), nil)
	if err != nil {
		return nil, err
	}

	resp, err := s.client.do(req)
	if err != nil {
		return nil, err
	}

	if err := expectStatus(resp, http.StatusOK); err != nil {
		resp.Body.Close()
		return nil, err
	}

	return resp.Body, nil
}

func (s *JobsService) artifactsURL(workspace, name string) string {
	return fmt.Sprintf("%s/api/v1/jobs/%s/%s/artifacts", s.client.baseURL, url.PathEscape(workspace), url.PathEscape(name))
}
