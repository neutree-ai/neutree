package controllers

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	datasetSourceURLEnv   = "CONTROL_PLANE_DATASET_SOURCE_URL"
	datasetMaxRequestsEnv = "DATASET_MAX_REQUESTS"

	datasetJobCPU            = "1"
	datasetJobMemory         = "2"
	datasetJobTimeoutSeconds = 1800
)

// Exit codes of llm-bench dataset extract that have their own reason.
var datasetExitReasons = map[int]string{
	3: v1.DatasetReasonNoMatchingRequests,
	4: v1.DatasetReasonContentTooLarge,
	5: v1.DatasetReasonNotConfigured,
}

// syncBuild drives a dataset that a job extracts from the access log.
func (c *DatasetController) syncBuild(dataset *v1.Dataset, status *v1.DatasetStatus) error {
	if dataset.Spec.Cancel {
		if err := c.releaseJob(dataset, status); err != nil {
			return err
		}

		status.Phase = v1.DatasetPhaseCANCELLED
		status.Reason = v1.DatasetReasonCancelled
		status.ErrorMessage = ""
		status.JobID = 0

		return c.updateStatus(dataset, status)
	}

	if status.JobID == 0 {
		return c.startBuild(dataset, status)
	}

	return c.trackBuild(dataset, status)
}

func (c *DatasetController) startBuild(dataset *v1.Dataset, status *v1.DatasetStatus) error {
	if c.apiExternalURL == "" {
		return c.fail(dataset, status, v1.DatasetReasonNotConfigured,
			"neutree-core has no --api-external-url, so a job cannot reach the control plane")
	}

	want, image, problem, err := c.buildJob(dataset)
	if err != nil {
		return c.reportTransient(dataset, status, err)
	}

	if problem != "" {
		return c.fail(dataset, status, v1.DatasetReasonInvalidSource, problem)
	}

	job, problem, imageMissing, err := datasetJob(dataset).claim(c.storage, c.imageService, want, image)
	if err != nil {
		return c.reportTransient(dataset, status, err)
	}

	if imageMissing {
		return c.fail(dataset, status, v1.DatasetReasonImageNotFound, problem)
	}

	if problem != "" {
		return c.fail(dataset, status, v1.DatasetReasonJobFailed, problem)
	}

	status.Phase = v1.DatasetPhaseBUILDING
	status.JobID = job.ID
	status.ErrorMessage = ""

	return c.updateStatus(dataset, status)
}

// buildJob returns the job that builds the dataset, and its image. problem is
// set when the source does not exist, which a retry does not fix.
func (c *DatasetController) buildJob(dataset *v1.Dataset) (job *v1.Job, image *jobImage, problem string, err error) {
	workspace, source := dataset.Metadata.Workspace, dataset.Spec.AccessLog
	if source == nil || source.MaxRequests == nil { // the database fills in the default
		return nil, nil, "spec.access_log is incomplete", nil
	}

	clusterName, problem, err := c.buildCluster(dataset)
	if err != nil || problem != "" {
		return nil, nil, problem, err
	}

	image, problem, err = llmBenchImage(c.storage, workspace, clusterName)
	if err != nil || problem != "" {
		return nil, nil, problem, err
	}

	cpu, memory, timeout := datasetJobCPU, datasetJobMemory, datasetJobTimeoutSeconds

	return &v1.Job{
		APIVersion: "v1",
		Kind:       "Job",
		Metadata: &v1.Metadata{
			Name:      datasetJob(dataset).name,
			Workspace: workspace,
			// Hides the job in the UI's job list. It grants nothing.
			Labels: map[string]string{ownerKindLabel: "Dataset"},
		},
		Spec: &v1.JobSpec{
			Cluster: clusterName,
			Image:   image.ref,
			Command: []string{"llm-bench", "dataset", "extract"},
			Env: map[string]string{
				datasetSourceURLEnv:   c.apiExternalURL + datasetJob(dataset).urlPath,
				datasetMaxRequestsEnv: strconv.Itoa(*source.MaxRequests),
			},
			Resources:      &v1.ResourceSpec{CPU: &cpu, Memory: &memory},
			TimeoutSeconds: &timeout,
		},
	}, image, "", nil
}

// buildCluster returns the cluster to run the build job on: the cluster of the
// Endpoint the dataset names, or else a usable cluster of the workspace.
func (c *DatasetController) buildCluster(dataset *v1.Dataset) (name, problem string, err error) {
	workspace, source := dataset.Metadata.Workspace, dataset.Spec.AccessLog

	if source.Endpoint != "" && source.EndpointType != v1.DatasetEndpointTypeExternalEndpoint {
		endpoints, err := c.storage.ListEndpoint(byWorkspaceName(workspace, source.Endpoint))
		if err != nil {
			return "", "", errors.Wrap(err, "failed to get the endpoint")
		}

		if len(endpoints) == 0 || endpoints[0].Spec == nil {
			return "", fmt.Sprintf("endpoint %s not found", source.Endpoint), nil
		}

		return endpoints[0].Spec.Cluster, "", nil
	}

	// A job created before a crash keeps its cluster, so that it still matches.
	job, err := datasetJob(dataset).find(c.storage)
	if err != nil {
		return "", "", err
	}

	if job != nil && job.Spec != nil && job.Metadata.DeletionTimestamp == "" {
		return job.Spec.Cluster, "", nil
	}

	return pickBuildCluster(c.storage, workspace)
}

// pickBuildCluster returns the Running cluster with the smallest ID whose
// image registry is connected.
func pickBuildCluster(s storage.Storage, workspace string) (name, problem string, err error) {
	byWorkspace := storage.ListOption{Filters: []storage.Filter{
		{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
	}}

	clusters, err := s.ListCluster(byWorkspace)
	if err != nil {
		return "", "", errors.Wrap(err, "failed to list the clusters")
	}

	registries, err := s.ListImageRegistry(byWorkspace)
	if err != nil {
		return "", "", errors.Wrap(err, "failed to list the image registries")
	}

	connected := map[string]bool{}

	for i := range registries {
		if registries[i].Metadata != nil && registries[i].Status != nil &&
			registries[i].Status.Phase == v1.ImageRegistryPhaseCONNECTED {
			connected[registries[i].Metadata.Name] = true
		}
	}

	sort.Slice(clusters, func(i, j int) bool { return clusters[i].ID < clusters[j].ID })

	found := false

	for i := range clusters {
		cl := &clusters[i]
		if cl.Metadata == nil || cl.Metadata.DeletionTimestamp != "" || cl.Spec == nil {
			continue
		}

		found = true

		if cl.Status != nil && cl.Status.Phase == v1.ClusterPhaseRunning && connected[cl.Spec.ImageRegistry] {
			return cl.Metadata.Name, "", nil
		}
	}

	if !found {
		return "", fmt.Sprintf("workspace %s has no cluster to run the build job", workspace), nil
	}

	return "", "", errors.Errorf("no cluster in workspace %s is Running with a connected image registry", workspace)
}

func (c *DatasetController) trackBuild(dataset *v1.Dataset, status *v1.DatasetStatus) error {
	job, err := c.storage.GetJob(strconv.Itoa(status.JobID))
	if err != nil && !errors.Is(err, storage.ErrResourceNotFound) {
		return c.reportTransient(dataset, status, errors.Wrap(err, "failed to get the build job"))
	}

	if err != nil || (job.Metadata != nil && job.Metadata.DeletionTimestamp != "") {
		return c.fail(dataset, status, v1.DatasetReasonJobFailed, "the build job was deleted")
	}

	jobStatus := v1.JobStatus{}
	if job.Status != nil {
		jobStatus = *job.Status
	}

	switch jobStatus.Phase {
	case v1.JobPhaseSUCCEEDED:
		return c.finishBuild(dataset, status)
	case v1.JobPhaseCANCELLED:
		return c.fail(dataset, status, v1.DatasetReasonJobFailed, "the build job was cancelled")
	case v1.JobPhaseFAILED:
		reason := v1.DatasetReasonJobFailed

		if jobStatus.Reason == v1.JobReasonExitCode && jobStatus.ExitCode != nil {
			if known, ok := datasetExitReasons[*jobStatus.ExitCode]; ok {
				reason = known
			}
		}

		return c.fail(dataset, status, reason, jobStatus.ErrorMessage)
	default:
		status.ErrorMessage = jobStatus.ErrorMessage

		return c.updateStatus(dataset, status)
	}
}

func (c *DatasetController) finishBuild(dataset *v1.Dataset, status *v1.DatasetStatus) error {
	var result struct {
		Result        string `json:"result"`
		ContentSHA256 string `json:"content_sha256"`
		ContentSize   int64  `json:"content_size"`
		Info          string `json:"info"`
	}

	if err := c.storage.CallDatabaseFunction("finish_dataset", map[string]interface{}{
		"p_dataset_id": dataset.ID,
		"p_job_id":     status.JobID,
	}, &result); err != nil {
		return c.reportTransient(dataset, status, errors.Wrap(err, "failed to store the content"))
	}

	switch result.Result {
	case "ok":
	case "missing":
		return c.fail(dataset, status, v1.DatasetReasonJobFailed, "the build job uploaded no complete result")
	default:
		// The user cancelled or deleted it in the meantime; the next sync sees that.
		klog.Infof("Dataset %s changed while its build finished", dataset.Metadata.WorkspaceName())
		return nil
	}

	info, err := base64.StdEncoding.DecodeString(result.Info)
	if err != nil {
		return errors.Wrap(err, "failed to decode dataset.json")
	}

	summary := &v1.DatasetSummary{}
	if err := json.Unmarshal(info, summary); err != nil || summary.Requests <= 0 {
		return c.fail(dataset, status, v1.DatasetReasonJobFailed, "the build job uploaded an invalid dataset.json")
	}

	status.Phase = v1.DatasetPhaseREADY
	status.ErrorMessage = ""
	status.ContentSHA256 = result.ContentSHA256
	status.ContentSize = result.ContentSize
	status.Summary = summary

	return c.updateStatus(dataset, status)
}

// cleanUpBuild removes the job of a Ready dataset. job_id is kept until then,
// so an interrupted cleanup is repeated.
func (c *DatasetController) cleanUpBuild(dataset *v1.Dataset, status *v1.DatasetStatus) error {
	if datasetFinished(status) {
		return nil
	}

	if err := c.releaseJob(dataset, status); err != nil {
		return err
	}

	status.JobID = 0

	return c.updateStatus(dataset, status)
}

// releaseJob soft-deletes the build job, if there is one.
func (c *DatasetController) releaseJob(dataset *v1.Dataset, status *v1.DatasetStatus) error {
	if dataset.Spec == nil || dataset.Spec.SourceType != v1.DatasetSourceAccessLog {
		return nil
	}

	return datasetJob(dataset).release(c.storage, status.JobID)
}

func (c *DatasetController) fail(dataset *v1.Dataset, status *v1.DatasetStatus, reason, message string) error {
	status.Phase = v1.DatasetPhaseFAILED
	status.Reason = reason
	status.ErrorMessage = message

	return c.updateStatus(dataset, status)
}

func datasetJob(dataset *v1.Dataset) ownedJob {
	return ownedJob{
		kind:      "dataset",
		workspace: dataset.Metadata.Workspace,
		name:      "dataset-" + strconv.Itoa(dataset.ID),
		urlEnv:    datasetSourceURLEnv,
		urlPath: fmt.Sprintf("/api/v1/datasets/%s/%s/source",
			url.PathEscape(dataset.Metadata.Workspace), url.PathEscape(dataset.Metadata.Name)),
	}
}
