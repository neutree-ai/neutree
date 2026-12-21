package controllers

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/component"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const ownerKindLabel = "neutree.ai/owner-kind"

// ownedJob names the job a controller runs for a dataset or a benchmark.
type ownedJob struct {
	workspace, name string
	// urlEnv holds the control plane URL of the resource, which ends with
	// urlPath. It tells our job from a job of somebody else.
	urlEnv, urlPath string
}

// claim returns the job, which it creates when there is none. taken means that
// a different job has the name.
func (o ownedJob) claim(s storage.Storage, want *v1.Job) (job *v1.Job, taken bool, err error) {
	if job, err = o.find(s); err != nil {
		return nil, false, err
	}

	if job == nil {
		if err = s.CreateJob(want); err != nil {
			return nil, false, errors.Wrapf(err, "failed to create job %s", o.name)
		}

		// Read it back for its ID.
		if job, err = o.find(s); err != nil {
			return nil, false, err
		}

		if job == nil {
			return nil, false, errors.Errorf("job %s disappeared after creation", o.name)
		}
	}

	if job.Metadata.DeletionTimestamp != "" {
		return nil, false, errors.Errorf("waiting for the deletion of an older job %s", o.name)
	}

	// Any user with job:create can take the name first. Recording job_id gives
	// a job access to the inputs, so the job must be exactly ours.
	same, _, err := util.JsonEqual(want.Spec, job.Spec)
	if err != nil {
		return nil, false, err
	}

	return job, !same, nil
}

// release soft-deletes the job, if there is one.
func (o ownedJob) release(s storage.Storage, jobID int) error {
	if jobID != 0 {
		job, err := s.GetJob(strconv.Itoa(jobID))
		if errors.Is(err, storage.ErrResourceNotFound) {
			return nil
		}

		if err != nil {
			return errors.Wrapf(err, "failed to get job %s", o.name)
		}

		return softDeleteJob(s, job)
	}

	// The job was perhaps created just before a crash, without its ID being
	// recorded. A job of somebody else with the same name is left alone.
	job, err := o.find(s)
	if err != nil {
		return err
	}

	if job == nil || job.Spec == nil || !strings.HasSuffix(job.Spec.Env[o.urlEnv], o.urlPath) {
		return nil
	}

	return softDeleteJob(s, job)
}

func (o ownedJob) find(s storage.Storage) (*v1.Job, error) {
	jobs, err := s.ListJob(byWorkspaceName(o.workspace, o.name))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to look for job %s", o.name)
	}

	if len(jobs) == 0 {
		return nil, nil //nolint:nilnil
	}

	return &jobs[0], nil
}

// llmBenchImage returns the llm-bench image in the registry of a cluster.
// problem is set when the cluster or the registry does not exist, which a
// retry does not fix.
func llmBenchImage(s storage.Storage, workspace, clusterName string) (image, problem string, err error) {
	clusters, err := s.ListCluster(byWorkspaceName(workspace, clusterName))
	if err != nil {
		return "", "", errors.Wrap(err, "failed to get the cluster")
	}

	if len(clusters) == 0 || clusters[0].Spec == nil {
		return "", fmt.Sprintf("cluster %s not found", clusterName), nil
	}

	registryName := clusters[0].Spec.ImageRegistry

	registries, err := s.ListImageRegistry(byWorkspaceName(workspace, registryName))
	if err != nil {
		return "", "", errors.Wrap(err, "failed to get the image registry")
	}

	if len(registries) == 0 || registries[0].Spec == nil {
		return "", fmt.Sprintf("image registry %s not found", registryName), nil
	}

	if registries[0].Status == nil || registries[0].Status.Phase != v1.ImageRegistryPhaseCONNECTED {
		return "", "", errors.Errorf("image registry %s is not connected", registryName)
	}

	prefix, err := util.GetImagePrefix(&registries[0])
	if err != nil {
		return "", "", err
	}

	return util.RewriteImageRef(prefix, "neutree/llm-bench:"+component.LLMBench), "", nil
}

func byWorkspaceName(workspace, name string) storage.ListOption {
	return storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(name)},
		},
	}
}
