package controllers

import (
	"strconv"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/dataset/builtin"
	"github.com/neutree-ai/neutree/internal/engine"
	"github.com/neutree-ai/neutree/internal/gatewaypolicy"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/storage"
)

type WorkspaceController struct {
	storage     storage.Storage
	syncHandler func(workspace *v1.Workspace) error // Added syncHandler field

	disableBuiltinEngines bool
	// builtinEngines returns the engines provisioned into every workspace.
	builtinEngines func() ([]*v1.Engine, error)
	// builtinRegistries is what this deployment provisions into every workspace.
	builtinRegistries model_registry.BuiltinConfig
	// builtinDatasets returns the datasets provisioned into every workspace.
	builtinDatasets func() ([]builtin.Dataset, error)
}

type WorkspaceControllerOption struct {
	Storage storage.Storage
	// DisableBuiltinEngines leaves engine creation and updates to the user.
	DisableBuiltinEngines bool
	// BuiltinEngines overrides the engine source; nil means engine.GetBuiltinEngines.
	BuiltinEngines func() ([]*v1.Engine, error)
	// BuiltinRegistries configures the built-in model registries. The zero value
	// provisions none, which is what an offline deployment wants.
	BuiltinRegistries model_registry.BuiltinConfig
	// BuiltinDatasets overrides the dataset catalog; nil means builtin.List.
	BuiltinDatasets func() ([]builtin.Dataset, error)
}

func NewWorkspaceController(option *WorkspaceControllerOption) (*WorkspaceController, error) {
	c := &WorkspaceController{
		storage:               option.Storage,
		disableBuiltinEngines: option.DisableBuiltinEngines,
		builtinEngines:        option.BuiltinEngines,
		builtinRegistries:     option.BuiltinRegistries,
		builtinDatasets:       option.BuiltinDatasets,
	}

	if c.builtinEngines == nil {
		c.builtinEngines = engine.GetBuiltinEngines
	}

	if c.builtinDatasets == nil {
		c.builtinDatasets = builtin.List
	}

	c.syncHandler = c.sync

	return c, nil
}

func (c *WorkspaceController) Reconcile(obj interface{}) error {
	workspace, ok := obj.(*v1.Workspace)
	if !ok {
		return errors.New("failed to assert obj to *v1.Workspace")
	}

	klog.V(4).Info("Reconcile workspace " + workspace.Metadata.Name)

	return c.syncHandler(workspace)
}

func (c *WorkspaceController) sync(obj *v1.Workspace) error {
	var err error
	workspaceIDStr := strconv.Itoa(obj.ID)

	if obj.Metadata != nil && obj.Metadata.DeletionTimestamp != "" {
		isForceDelete := v1.IsForceDelete(obj.Metadata.Annotations)

		if obj.Status != nil && obj.Status.Phase == v1.WorkspacePhaseDELETED {
			klog.Infof("Workspace %s already marked as deleted, removing from DB", obj.Metadata.Name)

			if err := gatewaypolicy.DeleteWorkspace(c.storage, obj.Metadata.Name); err != nil {
				return errors.Wrapf(err, "failed to delete gateway policies for workspace %s", obj.Metadata.Name)
			}

			err = c.storage.DeleteWorkspace(workspaceIDStr)
			if err != nil {
				if errors.Is(err, storage.ErrResourceNotFound) {
					klog.Warningf("Workspace %s not found during deletion, assuming already deleted", obj.Metadata.Name)
					return nil
				}

				return errors.Wrapf(err, "failed to delete workspace in DB %s", obj.Metadata.Name)
			}

			return nil
		}

		klog.Infof("Deleting workspace %s (force=%v)", obj.Metadata.Name, isForceDelete)

		deleteErr := c.DeleteWorkspaceEngine(obj)
		if deleteErr == nil {
			deleteErr = c.DeleteWorkspaceModelRegistry(obj)
		}

		if deleteErr == nil {
			deleteErr = c.softDeleteBenchmarks(obj)
		}

		if deleteErr == nil {
			deleteErr = c.softDeleteFinishedJobs(obj)
		}

		if deleteErr == nil {
			deleteErr = c.deleteBuiltinDatasets(obj)
		}

		// For non-force delete, return error immediately without updating status
		if deleteErr != nil && !isForceDelete {
			return deleteErr
		}

		// Update status for successful delete or force delete
		updateErr := c.updateStatus(obj, v1.WorkspacePhaseDELETED, deleteErr)
		if updateErr != nil {
			klog.Errorf("failed to update workspace %s status: %v", obj.Metadata.Name, updateErr)
			return errors.Wrapf(updateErr, "failed to update workspace %s status", obj.Metadata.Name)
		}

		LogForceDeletionWarning(isForceDelete, "workspace", obj.Metadata.Workspace, obj.Metadata.Name, deleteErr)

		return nil
	}

	// Handle creation/update (when not deleting)
	// If status is missing or PENDING, update it to CREATED.
	if obj.Status == nil || obj.Status.Phase == "" || obj.Status.Phase == v1.WorkspacePhasePENDING {
		klog.Infof("Workspace %s is PENDING or has no status, updating to CREATED", obj.Metadata.Name)
		err = c.updateStatus(obj, v1.WorkspacePhaseCREATED, nil)

		if err != nil {
			return errors.Wrapf(err, "failed to update workspace %s status to CREATED", obj.Metadata.Name)
		}

		return nil
	}
	// If status is CREATED, sync the workspace engine.
	if obj.Status.Phase == v1.WorkspacePhaseCREATED {
		err = c.syncWorkspaceEngine(*obj)
		if err != nil {
			return errors.Wrapf(err, "failed to sync workspace %s engine", obj.Metadata.Name)
		}

		err = c.syncWorkspaceModelRegistry(*obj)
		if err != nil {
			return errors.Wrapf(err, "failed to sync workspace %s model registry", obj.Metadata.Name)
		}

		err = c.syncWorkspaceDatasets(obj)
		if err != nil {
			return errors.Wrapf(err, "failed to sync workspace %s datasets", obj.Metadata.Name)
		}
	}

	// If already CREATED or DELETED (without deletion timestamp), do nothing.
	if obj.Status.Phase == v1.WorkspacePhaseCREATED || obj.Status.Phase == v1.WorkspacePhaseDELETED {
		klog.V(4).Infof("Workspace %s is already in phase %s, no action needed", obj.Metadata.Name, obj.Status.Phase)
		return nil
	}

	klog.Warningf("Workspace %s is in an unexpected phase %s", obj.Metadata.Name, obj.Status.Phase)

	return nil
}

func (c *WorkspaceController) updateStatus(obj *v1.Workspace, phase v1.WorkspacePhase, err error) error {
	newStatus := &v1.WorkspaceStatus{
		LastTransitionTime: FormatStatusTime(),
		Phase:              phase,
		ErrorMessage:       FormatErrorForStatus(err),
	}

	// Preserve existing fields if needed, e.g., ServiceURL
	if obj.Status != nil {
		newStatus.ServiceURL = obj.Status.ServiceURL
	}

	// Avoid unnecessary updates if status hasn't changed meaningfully
	// (simple check for phase and error message presence)
	if obj.Status != nil && obj.Status.Phase == newStatus.Phase &&
		(obj.Status.ErrorMessage != "") == (newStatus.ErrorMessage != "") {
		klog.V(4).Infof("Skipping status update for workspace %s, phase %s is already set", obj.Metadata.Name, phase)
		return nil
	}

	workspaceIDStr := strconv.Itoa(obj.ID)

	return c.storage.UpdateWorkspace(workspaceIDStr, &v1.Workspace{Status: newStatus})
}

func (c *WorkspaceController) syncWorkspaceEngine(workspace v1.Workspace) error {
	// Merging built-ins can overwrite versions imported under the same engine name.
	if c.disableBuiltinEngines {
		return nil
	}

	engines, err := c.builtinEngines()
	if err != nil {
		return errors.Wrapf(err, "failed to get engines for workspace %s", workspace.Metadata.Name)
	}

	// set workspace name to engine metadata
	for i := range engines {
		engines[i].Metadata.Workspace = workspace.Metadata.Name
	}

	for _, engine := range engines {
		if err := c.createOrUpdateEngine(engine); err != nil {
			return errors.Wrapf(err, "failed to create or update engine %s for workspace %s",
				engine.Metadata.Name, workspace.Metadata.Name)
		}
	}

	return nil
}

func (c *WorkspaceController) createOrUpdateEngine(engine *v1.Engine) error {
	engines, err := c.storage.ListEngine(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->name",
				Operator: "eq",
				Value:    strconv.Quote(engine.Metadata.Name),
			},
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(engine.Metadata.Workspace),
			},
		},
	})

	if err != nil {
		return errors.Wrapf(err, "failed to list engines for workspace %s", engine.Metadata.Workspace)
	}

	if len(engines) == 0 {
		if err := c.storage.CreateEngine(engine); err != nil {
			return errors.Wrapf(err, "failed to create engine %s/%s",
				engine.Metadata.Workspace, engine.Metadata.Name)
		}

		return nil
	}

	originalEngine := engines[0]
	originalEngineID := originalEngine.ID

	originalSpecCopy, err := util.DeepCopyObject(originalEngine.Spec)
	if err != nil {
		return errors.Wrapf(err, "failed to deep copy engine spec %s/%s",
			engine.Metadata.Workspace, engine.Metadata.Name)
	}

	final := util.MergeEngine(&originalEngine, engine)

	eq, _, err := util.JsonEqual(final.Spec, originalSpecCopy)
	if err != nil {
		return errors.Wrapf(err, "failed to compare engine spec %s/%s",
			engine.Metadata.Workspace, engine.Metadata.Name)
	}

	if eq {
		// No update needed
		return nil
	}

	return c.storage.UpdateEngine(strconv.Itoa(originalEngineID), final)
}

func (c *WorkspaceController) DeleteWorkspaceEngine(workspace *v1.Workspace) error {
	engines, err := c.storage.ListEngine(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(workspace.Metadata.Name),
			},
		},
	})
	if err != nil {
		return errors.Wrapf(err, "failed to list engines for workspace %s", workspace.Metadata.Name)
	}

	for _, engine := range engines {
		if err = c.storage.DeleteEngine(strconv.Itoa(engine.ID)); err != nil {
			return errors.Wrapf(err, "failed to delete engine %s/%s",
				workspace.Metadata.Name, engine.Metadata.Name)
		}
	}

	return nil
}

// softDeleteBenchmarks hands the workspace's benchmarks to the benchmark
// controller. That includes unfinished ones, which the API does not let
// through: their gateway key must not outlive the workspace.
func (c *WorkspaceController) softDeleteBenchmarks(workspace *v1.Workspace) error {
	benchmarks, err := c.storage.ListBenchmark(storage.ListOption{
		Filters: []storage.Filter{
			{Column: "metadata->workspace", Operator: "eq", Value: strconv.Quote(workspace.Metadata.Name)},
		},
	})
	if err != nil {
		return errors.Wrapf(err, "failed to list benchmarks for workspace %s", workspace.Metadata.Name)
	}

	for i := range benchmarks {
		if benchmarks[i].Metadata == nil || benchmarks[i].Metadata.DeletionTimestamp != "" {
			continue
		}

		// metadata is a composite column, so the whole of it is sent.
		metadata := *benchmarks[i].Metadata
		metadata.DeletionTimestamp = FormatStatusTime()

		if err := c.storage.UpdateBenchmark(benchmarks[i].GetID(), &v1.Benchmark{Metadata: &metadata}); err != nil {
			return errors.Wrapf(err, "failed to soft delete benchmark %s", metadata.WorkspaceName())
		}
	}

	return nil
}

// softDeleteFinishedJobs hands the workspace's finished jobs to the job
// controller for cleanup. Unfinished jobs are left alone: the API already
// refuses to delete a workspace that has them.
func (c *WorkspaceController) softDeleteFinishedJobs(workspace *v1.Workspace) error {
	jobs, err := c.storage.ListJob(storage.ListOption{
		Filters: []storage.Filter{
			{
				Column:   "metadata->workspace",
				Operator: "eq",
				Value:    strconv.Quote(workspace.Metadata.Name),
			},
		},
	})
	if err != nil {
		return errors.Wrapf(err, "failed to list jobs for workspace %s", workspace.Metadata.Name)
	}

	for i := range jobs {
		job := &jobs[i]
		if job.Status == nil || !job.Status.Phase.IsTerminal() {
			continue
		}

		if err := softDeleteJob(c.storage, job); err != nil {
			return err
		}
	}

	return nil
}
