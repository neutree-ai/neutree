package controllers

import (
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/pkg/storage"
)

type ModelRegistryController struct {
	storage storage.Storage
	stats   model_registry.StatsAggregator
	// checkedAtWriteInterval is how far the recorded check time may trail the real
	// one before an otherwise unchanged status is written back.
	checkedAtWriteInterval time.Duration
	// now overrides the clock in tests.
	now func() time.Time
	// inboxTimeout overrides model_registry.NFSHealthCheckTimeout in tests.
	inboxTimeout time.Duration
	// uploadIdleTimeout is how long an upload session may sit idle; zero uses
	// bentoml.UploadIdleTimeout.
	uploadIdleTimeout time.Duration

	inboxMu    sync.Mutex
	inboxTasks map[int]*inboxTask

	syncHandler func(modelRegistry *v1.ModelRegistry) error
}

type ModelRegistryControllerOption struct {
	Storage storage.Storage
	// StatsStaleAfter overrides how long collected registry counters stay usable
	// before the tree is walked again. Zero uses the package default.
	StatsStaleAfter time.Duration
	// CheckedAtWriteInterval overrides how often an unchanged reachability result
	// is persisted purely to advance its timestamp. Zero uses the package default.
	CheckedAtWriteInterval time.Duration
	// UploadIdleTimeout overrides how long an upload session may go without
	// activity before it is removed. Zero uses the package default.
	UploadIdleTimeout time.Duration
}

func NewModelRegistryController(option *ModelRegistryControllerOption) (*ModelRegistryController, error) {
	c := &ModelRegistryController{
		storage:                option.Storage,
		stats:                  model_registry.StatsAggregator{StaleAfter: option.StatsStaleAfter},
		checkedAtWriteInterval: option.CheckedAtWriteInterval,
		uploadIdleTimeout:      option.UploadIdleTimeout,
	}

	c.syncHandler = c.sync

	return c, nil
}

func (c *ModelRegistryController) clock() time.Time {
	if c.now == nil {
		return time.Now()
	}

	return c.now()
}

func (c *ModelRegistryController) Reconcile(obj interface{}) error {
	modelRegistry, ok := obj.(*v1.ModelRegistry)
	if !ok {
		return errors.New("failed to assert obj to *v1.ModelRegistry")
	}

	klog.V(4).Info("Reconcile model registry " + modelRegistry.Metadata.Name)

	return c.syncHandler(modelRegistry)
}

func (c *ModelRegistryController) sync(obj *v1.ModelRegistry) (err error) {
	var (
		modelRegistry model_registry.ModelRegistry
		// stats is what this reconcile will persist. It starts as whatever was
		// observed, so a reconcile that does not measure the registry still writes
		// the counters back — PostgREST replaces the whole status column.
		stats          = currentStats(obj)
		statsRefreshed bool
		// inbox starts as the stored one and is written only when this reconcile
		// learns something new about it; NextStatus carries it forward otherwise.
		inbox        = currentInbox(obj)
		inboxChanged bool
	)

	// Handle deletion early - bypass defer block for already-deleted resources
	if obj.Metadata != nil && obj.Metadata.DeletionTimestamp != "" {
		return c.syncDeletion(obj)
	}

	// Reaching here means the registry was checked, whatever the outcome.
	defer func() {
		// Determine phase based on error
		phase := v1.ModelRegistryPhaseCONNECTED
		if err != nil {
			phase = v1.ModelRegistryPhaseFAILED
		}

		errMessage := FormatErrorForStatus(err)
		now := c.clock()

		// What is written back, and when, is decided in one place shared with the retry
		// endpoint.
		if !model_registry.NeedsStatusWrite(obj.Status, phase, errMessage, statsRefreshed || inboxChanged,
			now, c.checkedAtWriteInterval) {
			return
		}

		newStatus := model_registry.NextStatus(obj.Status, phase, errMessage, now)
		newStatus.Stats = stats

		if inboxChanged {
			newStatus.Inbox = inbox
		}

		updateErr := c.updateStatus(obj, newStatus)
		if updateErr != nil {
			klog.Errorf("failed to update model registry %s/%s status: %v",
				obj.Metadata.Workspace, obj.Metadata.Name, updateErr)
		}
	}()

	modelRegistry, err = model_registry.NewModelRegistry(obj)
	if err != nil {
		return errors.Wrapf(err, "failed to create model registry %s/%s",
			obj.Metadata.Workspace, obj.Metadata.Name)
	}

	if obj.Status != nil && obj.Status.Phase == v1.ModelRegistryPhaseFAILED {
		// A failed registry is reconnected from scratch. If other clients are reading
		// through the backing mount right now, it is not this reconcile's to tear
		// down: they were served fine, so the mount works, and removing it would
		// break their reads to fix a status. Connect below is then a no-op.
		if err = modelRegistry.Disconnect(); err != nil {
			if !errors.Is(err, model_registry.ErrMountBusy) {
				return errors.Wrapf(err, "failed to disconnect model registry %s/%s",
					obj.Metadata.Workspace, obj.Metadata.Name)
			}

			klog.V(4).Infof("model registry %s/%s is still being read, keeping its mount: %v",
				obj.Metadata.Workspace, obj.Metadata.Name, err)

			err = nil
		}
	}

	if err = modelRegistry.Connect(); err != nil {
		return errors.Wrapf(err, "failed to connect model registry %s/%s",
			obj.Metadata.Workspace, obj.Metadata.Name)
	}

	// This reconcile is one more reader of a mount point shared with every request
	// handler, so it gives its lease back when it is done. It does not tear the
	// mount down — releasing a lease never does — the mount stays up for the next
	// reader, and only deletion or a reconnect after failure removes it.
	defer func() {
		if disconnectErr := modelRegistry.Disconnect(); disconnectErr != nil {
			klog.Warningf("failed to release model registry %s/%s connection: %v",
				obj.Metadata.Workspace, obj.Metadata.Name, disconnectErr)
		}
	}()

	// A store the server cannot write to (root_squash) still serves reads, so an
	// inbox failure is reported in status.inbox and never fails the registry.
	if inboxRegistry, ok := modelRegistry.(model_registry.InboxRegistry); ok {
		if next := c.syncInbox(obj, inboxRegistry); next != nil && (inbox == nil || *inbox != *next) {
			inbox, inboxChanged = next, true
		}
	} else if uploads, ok := modelRegistry.(model_registry.UploadRegistry); ok {
		// A local store cannot hang the way a hard NFS mount can, so it is
		// cleaned in line; NFS stores are cleaned on the inbox pass.
		c.cleanupUploads(obj.Metadata.Workspace+"/"+obj.Metadata.Name, uploads)
	}

	if err = modelRegistry.HealthyCheck(); err != nil {
		return errors.Wrapf(err, "health check failed for model registry %s/%s",
			obj.Metadata.Workspace, obj.Metadata.Name)
	}

	if obj.Status != nil && obj.Status.Phase == v1.ModelRegistryPhaseCONNECTED {
		// Measured only here, on a registry known to be reachable right now, and
		// only when the previous counters have gone stale. This is also why an
		// unreachable registry keeps its last known counters: the code that would
		// overwrite them never runs.
		stats, statsRefreshed = c.stats.Refresh(modelRegistry, stats, obj.Metadata.WorkspaceName())
	}

	return nil
}

// inboxTask is one EnsureInbox+CleanupInbox pass. On a hard NFS mount it may
// never return, so it runs apart from the reconcile and at most one per
// registry exists: later reconciles collect its result instead of piling more
// stuck goroutines on top of it.
type inboxTask struct {
	done   chan struct{}
	status *v1.ModelRegistryInboxStatus
}

// syncInbox returns the inbox status this reconcile learned, or nil when an
// earlier pass is still running and the stored status should stand.
func (c *ModelRegistryController) syncInbox(obj *v1.ModelRegistry,
	registry model_registry.InboxRegistry) *v1.ModelRegistryInboxStatus {
	timeout := c.inboxTimeout
	if timeout <= 0 {
		timeout = model_registry.NFSHealthCheckTimeout
	}

	c.inboxMu.Lock()

	task, running := c.inboxTasks[obj.ID]
	if !running {
		task = &inboxTask{done: make(chan struct{})}

		if c.inboxTasks == nil {
			c.inboxTasks = map[int]*inboxTask{}
		}

		c.inboxTasks[obj.ID] = task

		go c.runInboxTask(obj.Metadata.Workspace+"/"+obj.Metadata.Name, registry, task)
	}

	c.inboxMu.Unlock()

	// Only the reconcile that started a pass waits for it; one that finds it
	// still running would otherwise stall on the same hung export again.
	if running {
		select {
		case <-task.done:
			c.forgetInboxTask(obj.ID, task)

			return task.status
		default:
			return nil
		}
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-task.done:
		c.forgetInboxTask(obj.ID, task)

		return task.status
	case <-timer.C:
		return &v1.ModelRegistryInboxStatus{Ready: false,
			Message: fmt.Sprintf("the store did not answer within %s while preparing inbox/", timeout)}
	}
}

func (c *ModelRegistryController) forgetInboxTask(id int, task *inboxTask) {
	c.inboxMu.Lock()
	defer c.inboxMu.Unlock()

	if c.inboxTasks[id] == task {
		delete(c.inboxTasks, id)
	}
}

func (c *ModelRegistryController) runInboxTask(name string, registry model_registry.InboxRegistry, task *inboxTask) {
	defer close(task.done)

	if uploads, ok := registry.(model_registry.UploadRegistry); ok {
		defer c.cleanupUploads(name, uploads)
	}

	task.status = &v1.ModelRegistryInboxStatus{Ready: true}

	if err := registry.EnsureInbox(); err != nil {
		task.status = &v1.ModelRegistryInboxStatus{Ready: false, Message: err.Error()}

		return
	}

	if err := registry.CleanupInbox(c.clock()); err != nil {
		klog.V(4).Infof("inbox cleanup of model registry %s: %v", name, err)
	}
}

func (c *ModelRegistryController) cleanupUploads(name string, registry model_registry.UploadRegistry) {
	if err := registry.CleanupUploads(c.clock(), c.uploadIdleTimeout); err != nil {
		klog.V(4).Infof("upload cleanup of model registry %s: %v", name, err)
	}
}

// syncDeletion drives a registry marked for deletion to its final state. It
// bypasses the status defer of the normal path: the phase here is decided by
// whether the disconnect worked, not by the reconcile's error.
func (c *ModelRegistryController) syncDeletion(obj *v1.ModelRegistry) error {
	isForceDelete := v1.IsForceDelete(obj.Metadata.Annotations)

	if obj.Status != nil && obj.Status.Phase == v1.ModelRegistryPhaseDELETED {
		klog.Info("Model registry " + obj.Metadata.Name + " is already deleted, delete resource from storage")

		if err := c.storage.DeleteModelRegistry(strconv.Itoa(obj.ID)); err != nil {
			return errors.Wrapf(err, "failed to delete model registry %s/%s from DB",
				obj.Metadata.Workspace, obj.Metadata.Name)
		}

		return nil
	}

	klog.Infof("Deleting model registry %s (force=%v)", obj.Metadata.Name, isForceDelete)

	// For deletion, we need to track if it succeeds to set correct phase
	deleteErr := func() error {
		modelRegistry, err := model_registry.NewModelRegistry(obj)
		if err != nil {
			// only disconnect model registry when it config is correct.
			return nil
		}

		if err = modelRegistry.Disconnect(); err != nil {
			return errors.Wrapf(err, "failed to disconnect model registry %s/%s",
				obj.Metadata.Workspace, obj.Metadata.Name)
		}

		return nil
	}()

	// Update status to DELETED if successful, or FAILED if not
	// For force delete, always mark as DELETED even if there were errors
	phase := v1.ModelRegistryPhaseDELETED
	if deleteErr != nil && !isForceDelete {
		phase = v1.ModelRegistryPhaseFAILED
	}

	// A deletion is not a reachability check, so the recorded check time is carried
	// over rather than moved.
	newStatus := model_registry.NextStatus(obj.Status, phase, FormatErrorForStatus(deleteErr), c.clock())
	newStatus.LastCheckedAt = currentCheckedAt(obj)

	updateErr := c.updateStatus(obj, newStatus)
	if updateErr != nil {
		klog.Errorf("failed to update model registry %s/%s status: %v",
			obj.Metadata.Workspace, obj.Metadata.Name, updateErr)
	}

	LogForceDeletionWarning(isForceDelete, "model registry", obj.Metadata.Workspace, obj.Metadata.Name, deleteErr)

	klog.Info("Model registry " + obj.Metadata.Name + " deletion processed")

	// Return the original delete error if any, unless it's a force delete
	if deleteErr != nil && !isForceDelete {
		return deleteErr
	}

	return nil
}

func currentStats(obj *v1.ModelRegistry) *v1.ModelRegistryStats {
	if obj.Status == nil {
		return nil
	}

	return obj.Status.Stats
}

func currentInbox(obj *v1.ModelRegistry) *v1.ModelRegistryInboxStatus {
	if obj.Status == nil {
		return nil
	}

	return obj.Status.Inbox
}

func currentCheckedAt(obj *v1.ModelRegistry) string {
	if obj.Status == nil {
		return ""
	}

	return obj.Status.LastCheckedAt
}

// updateStatus persists a status built by model_registry.NextStatus.
//
// PostgREST replaces a composite-type column as a whole, so every attribute has
// to be present in what is passed here — carried forward when this reconcile did
// not produce a new value — or a phase change wipes the statistics and the check
// time with it.
func (c *ModelRegistryController) updateStatus(obj *v1.ModelRegistry, newStatus *v1.ModelRegistryStatus) error {
	return c.storage.UpdateModelRegistry(strconv.Itoa(obj.ID), &v1.ModelRegistry{Status: newStatus})
}
