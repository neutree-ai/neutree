package controllers

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/component"
	"github.com/neutree-ai/neutree/internal/registry"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	ownerKindLabel = "neutree.ai/owner-kind"

	// Short, because a slow registry holds up a worker of the controller.
	imageCheckTimeout = 5 * time.Second
)

// ownedJob names the job a controller runs for a dataset or a benchmark.
type ownedJob struct {
	// kind is the resource in lower case.
	kind, workspace, name string
	// urlEnv holds the control plane URL of the resource, which ends with
	// urlPath. It tells our job from a job of somebody else.
	urlEnv, urlPath string
}

// claim returns the job, which it creates when there is none. problem is set
// when a retry does not help: the registry does not have the image, or a
// different job has the name. imageMissing tells the first from the second.
func (o ownedJob) claim(s storage.Storage, images registry.ImageService, want *v1.Job, image *jobImage) (
	job *v1.Job, problem string, imageMissing bool, err error,
) {
	if job, err = o.find(s); err != nil {
		return nil, "", false, err
	}

	if job == nil {
		// Only now: a job that exists may already run.
		if image.missing(images) {
			return nil, fmt.Sprintf("image %s is not in the image registry; import the llm-bench package with `neutree-cli import tool`",
				image.ref), true, nil
		}

		if err = s.CreateJob(want); err != nil {
			return nil, "", false, errors.Wrapf(err, "failed to create job %s", o.name)
		}

		// Read it back for its ID.
		if job, err = o.find(s); err != nil {
			return nil, "", false, err
		}

		if job == nil {
			return nil, "", false, errors.Errorf("job %s disappeared after creation", o.name)
		}
	}

	if job.Metadata.DeletionTimestamp != "" {
		return nil, "", false, errors.Errorf("waiting for the deletion of an older job %s", o.name)
	}

	// Any user with job:create can take the name first. Recording job_id gives
	// a job access to the inputs, so the job must be exactly ours.
	same, _, err := util.JsonEqual(want.Spec, job.Spec)
	if err != nil {
		return nil, "", false, err
	}

	if !same {
		return nil, fmt.Sprintf("another job is already named %s; delete it and create the %s again", o.name, o.kind), false, nil
	}

	return job, "", false, nil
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

// jobImage is an image in the image registry of a cluster.
type jobImage struct {
	ref      string
	registry *v1.ImageRegistry
}

// missing reports whether the registry answers that it does not have the image.
// It is false when the check fails, because the cluster may still get the image.
func (i *jobImage) missing(images registry.ImageService) bool {
	ctx, cancel := context.WithTimeout(context.Background(), imageCheckTimeout)
	defer cancel()

	exists, err := images.CheckImageExists(ctx, i.ref, registryAuthenticator(i.registry), util.IsHTTPRegistryURL(i.registry.Spec.URL))
	if err != nil {
		klog.Warningf("Creating the job without knowing whether its image exists: %v", err)
		return false
	}

	return !exists
}

// llmBenchImage returns the llm-bench image in the registry of a cluster.
// problem is set when the cluster or the registry does not exist, which a
// retry does not fix.
func llmBenchImage(s storage.Storage, workspace, clusterName string) (image *jobImage, problem string, err error) {
	clusters, err := s.ListCluster(byWorkspaceName(workspace, clusterName))
	if err != nil {
		return nil, "", errors.Wrap(err, "failed to get the cluster")
	}

	if len(clusters) == 0 || clusters[0].Spec == nil {
		return nil, fmt.Sprintf("cluster %s not found", clusterName), nil
	}

	registryName := clusters[0].Spec.ImageRegistry

	registries, err := s.ListImageRegistry(byWorkspaceName(workspace, registryName))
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

	return &jobImage{
		ref:      util.RewriteImageRef(prefix, "neutree/llm-bench:"+component.LLMBench),
		registry: &registries[0],
	}, "", nil
}

// registryAuthenticator is anonymous when the registry has no credentials: some
// registries refuse an empty Authorization header.
func registryAuthenticator(imageRegistry *v1.ImageRegistry) authn.Authenticator {
	config := imageRegistry.Spec.AuthConfig
	if config.Username == "" && config.Password == "" && config.Auth == "" {
		return authn.Anonymous
	}

	return authn.FromConfig(authn.AuthConfig{Username: config.Username, Password: config.Password, Auth: config.Auth})
}

func byWorkspaceName(workspace, name string) storage.ListOption {
	return storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace)},
			{Column: "metadata->name", Operator: "eq", Value: strconv.Quote(name)},
		},
	}
}
