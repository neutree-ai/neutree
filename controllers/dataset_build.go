package controllers

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/component"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	datasetSourceURLEnv   = "CONTROL_PLANE_DATASET_SOURCE_URL"
	datasetMaxRequestsEnv = "DATASET_MAX_REQUESTS"

	datasetOwnerKindLabel = "neutree.ai/owner-kind"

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

	want, problem, err := c.buildJob(dataset)
	if err != nil {
		return c.reportTransient(dataset, status, err)
	}

	if problem != "" {
		return c.fail(dataset, status, v1.DatasetReasonInvalidSource, problem)
	}

	job, err := c.findJob(dataset)
	if err != nil {
		return c.reportTransient(dataset, status, err)
	}

	if job == nil {
		if err := c.storage.CreateJob(want); err != nil {
			return c.reportTransient(dataset, status, errors.Wrap(err, "failed to create the build job"))
		}

		// Read it back for its ID.
		if job, err = c.findJob(dataset); err != nil {
			return c.reportTransient(dataset, status, err)
		}

		if job == nil {
			return c.reportTransient(dataset, status, errors.New("the build job disappeared after creation"))
		}
	}

	if job.Metadata.DeletionTimestamp != "" {
		return c.reportTransient(dataset, status, errors.Errorf("waiting for the deletion of an older job %s", job.Metadata.Name))
	}

	// Any user with job:create can take the name first. Recording job_id gives
	// a job access to the access log, so the job must be exactly ours.
	same, _, err := util.JsonEqual(want.Spec, job.Spec)
	if err != nil {
		return err
	}

	if !same {
		return c.fail(dataset, status, v1.DatasetReasonJobFailed,
			fmt.Sprintf("another job is already named %s; delete it and create the dataset again", job.Metadata.Name))
	}

	status.Phase = v1.DatasetPhaseBUILDING
	status.JobID = job.ID
	status.ErrorMessage = ""

	return c.updateStatus(dataset, status)
}

// buildJob returns the job that builds the dataset. problem is set when the
// source does not exist, which a retry does not fix.
func (c *DatasetController) buildJob(dataset *v1.Dataset) (job *v1.Job, problem string, err error) {
	workspace, source := dataset.Metadata.Workspace, dataset.Spec.AccessLog
	if source == nil || source.MaxRequests == nil { // the database fills in the default
		return nil, "spec.access_log is incomplete", nil
	}

	clusterName, problem, err := c.buildCluster(dataset)
	if err != nil || problem != "" {
		return nil, problem, err
	}

	clusters, err := c.storage.ListCluster(byWorkspaceName(workspace, clusterName))
	if err != nil {
		return nil, "", errors.Wrap(err, "failed to get the cluster")
	}

	if len(clusters) == 0 || clusters[0].Spec == nil {
		return nil, fmt.Sprintf("cluster %s not found", clusterName), nil
	}

	registryName := clusters[0].Spec.ImageRegistry

	registries, err := c.storage.ListImageRegistry(byWorkspaceName(workspace, registryName))
	if err != nil {
		return nil, "", errors.Wrap(err, "failed to get the image registry")
	}

	if len(registries) == 0 || registries[0].Spec == nil {
		return nil, fmt.Sprintf("image registry %s not found", registryName), nil
	}

	if registries[0].Status == nil || registries[0].Status.Phase != v1.ImageRegistryPhaseCONNECTED {
		return nil, "", errors.Errorf("image registry %s is not connected", registryName)
	}

	prefix, err := util.GetImagePrefix(&registries[0])
	if err != nil {
		return nil, "", err
	}

	cpu, memory, timeout := datasetJobCPU, datasetJobMemory, datasetJobTimeoutSeconds

	return &v1.Job{
		APIVersion: "v1",
		Kind:       "Job",
		Metadata: &v1.Metadata{
			Name:      datasetJobName(dataset),
			Workspace: workspace,
			// Hides the job in the UI's job list. It grants nothing.
			Labels: map[string]string{datasetOwnerKindLabel: "Dataset"},
		},
		Spec: &v1.JobSpec{
			Cluster: clusterName,
			Image:   util.RewriteImageRef(prefix, "neutree/llm-bench:"+component.LLMBench),
			Command: []string{"llm-bench", "dataset", "extract"},
			Env: map[string]string{
				datasetSourceURLEnv:   c.apiExternalURL + datasetSourcePath(dataset),
				datasetMaxRequestsEnv: strconv.Itoa(*source.MaxRequests),
			},
			Resources:      &v1.ResourceSpec{CPU: &cpu, Memory: &memory},
			TimeoutSeconds: &timeout,
		},
	}, "", nil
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
	job, err := c.findJob(dataset)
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
// so an interrupted cleanup is repeated. A failed job stays for its logs.
func (c *DatasetController) cleanUpBuild(dataset *v1.Dataset, status *v1.DatasetStatus) error {
	if status.Phase != v1.DatasetPhaseREADY || status.JobID == 0 {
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

	if status.JobID != 0 {
		job, err := c.storage.GetJob(strconv.Itoa(status.JobID))
		if errors.Is(err, storage.ErrResourceNotFound) {
			return nil
		}

		if err != nil {
			return errors.Wrap(err, "failed to get the build job")
		}

		return softDeleteJob(c.storage, job)
	}

	// The job was perhaps created just before a crash, without its ID being
	// recorded. A job of somebody else with the same name is left alone.
	job, err := c.findJob(dataset)
	if err != nil {
		return err
	}

	if job == nil || job.Spec == nil || !strings.HasSuffix(job.Spec.Env[datasetSourceURLEnv], datasetSourcePath(dataset)) {
		return nil
	}

	return softDeleteJob(c.storage, job)
}

func (c *DatasetController) findJob(dataset *v1.Dataset) (*v1.Job, error) {
	jobs, err := c.storage.ListJob(byWorkspaceName(dataset.Metadata.Workspace, datasetJobName(dataset)))
	if err != nil {
		return nil, errors.Wrap(err, "failed to look for the build job")
	}

	if len(jobs) == 0 {
		return nil, nil //nolint:nilnil
	}

	return &jobs[0], nil
}

func (c *DatasetController) fail(dataset *v1.Dataset, status *v1.DatasetStatus, reason, message string) error {
	status.Phase = v1.DatasetPhaseFAILED
	status.Reason = reason
	status.ErrorMessage = message

	return c.updateStatus(dataset, status)
}

func datasetJobName(dataset *v1.Dataset) string {
	return "dataset-" + strconv.Itoa(dataset.ID)
}

func datasetSourcePath(dataset *v1.Dataset) string {
	return fmt.Sprintf("/api/v1/datasets/%s/%s/source",
		url.PathEscape(dataset.Metadata.Workspace), url.PathEscape(dataset.Metadata.Name))
}

func byWorkspaceName(workspace, name string) storage.ListOption {
	return storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(name)},
		},
	}
}
