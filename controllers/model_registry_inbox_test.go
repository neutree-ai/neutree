package controllers

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
	modelregistrymocks "github.com/neutree-ai/neutree/internal/model_registry/mocks"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

type fakeInboxRegistry struct {
	*modelregistrymocks.MockModelRegistry
	ensureErr      error
	uploadCleanups int
}

func (f *fakeInboxRegistry) UploadRoot() (string, error) { return "", nil }

func (f *fakeInboxRegistry) CleanupUploads(time.Time) error {
	f.uploadCleanups++

	return nil
}

func (f *fakeInboxRegistry) EnsureInbox() error { return f.ensureErr }

func (f *fakeInboxRegistry) ListInbox(context.Context) ([]bentoml.InboxEntry, error) { return nil, nil }

func (f *fakeInboxRegistry) ImportFromInbox(context.Context, string, string, string, bool) (*v1.ModelVersion, []bentoml.Problem, error) {
	return nil, nil, nil
}

// An inbox that cannot be created is a status field, written once, and never
// fails the registry. It used to be a warning on every reconcile.
func TestModelRegistryController_InboxStatus(t *testing.T) {
	mockModel := &modelregistrymocks.MockModelRegistry{}
	mockModel.On("Connect").Return(nil)
	mockModel.On("Disconnect").Return(nil)
	mockModel.On("HealthyCheck").Return(nil)
	mockModel.On("CollectUsage").Return(&model_registry.RegistryUsage{}, nil).Maybe()

	registry := &fakeInboxRegistry{MockModelRegistry: mockModel, ensureErr: assert.AnError}

	orig := model_registry.NewModelRegistry
	model_registry.NewModelRegistry = func(*v1.ModelRegistry) (model_registry.ModelRegistry, error) { return registry, nil }

	t.Cleanup(func() { model_registry.NewModelRegistry = orig })

	obj := &v1.ModelRegistry{
		ID:       1,
		Metadata: &v1.Metadata{Name: "nfs", Workspace: "default"},
		Status: &v1.ModelRegistryStatus{Phase: v1.ModelRegistryPhaseCONNECTED,
			Stats: &v1.ModelRegistryStats{ModelCount: 2, StatsUpdatedAt: time.Now().UTC().Format(time.RFC3339)}},
	}

	storage := &storagemocks.MockStorage{}
	storage.On("UpdateModelRegistry", "1", mock.Anything).Run(func(args mock.Arguments) {
		written := args.Get(1).(*v1.ModelRegistry) //nolint:errcheck
		obj.Status = written.Status
	}).Return(nil)

	c := &ModelRegistryController{storage: storage}

	for range 5 {
		assert.NoError(t, c.sync(obj))
	}

	storage.AssertNumberOfCalls(t, "UpdateModelRegistry", 1)
	assert.Equal(t, v1.ModelRegistryPhaseCONNECTED, obj.Status.Phase)
	assert.Equal(t, &v1.ModelRegistryInboxStatus{Ready: false, Message: assert.AnError.Error()}, obj.Status.Inbox)
	assert.Equal(t, 2, obj.Status.Stats.ModelCount, "inbox writes carry stats forward")
	assert.Equal(t, 5, registry.uploadCleanups, "the store is cleaned without an inbox too")

	registry.ensureErr = nil
	assert.NoError(t, c.sync(obj))

	storage.AssertNumberOfCalls(t, "UpdateModelRegistry", 2)
	assert.Equal(t, &v1.ModelRegistryInboxStatus{Ready: true}, obj.Status.Inbox)
	assert.Equal(t, 6, registry.uploadCleanups, "one cleanup per pass")
}

type blockingInboxRegistry struct {
	*fakeInboxRegistry
	release chan struct{}
	ensures atomic.Int32
}

func (b *blockingInboxRegistry) EnsureInbox() error {
	b.ensures.Add(1)
	<-b.release

	return nil
}

// A hung export must not hang the reconcile, and reconciles that come while
// the first pass is still stuck must not start more passes.
func TestModelRegistryController_InboxHangIsBounded(t *testing.T) {
	mockModel := &modelregistrymocks.MockModelRegistry{}
	mockModel.On("Connect").Return(nil)
	mockModel.On("Disconnect").Return(nil)
	mockModel.On("HealthyCheck").Return(nil)
	mockModel.On("CollectUsage").Return(&model_registry.RegistryUsage{}, nil).Maybe()

	registry := &blockingInboxRegistry{
		fakeInboxRegistry: &fakeInboxRegistry{MockModelRegistry: mockModel},
		release:           make(chan struct{}),
	}

	orig := model_registry.NewModelRegistry
	model_registry.NewModelRegistry = func(*v1.ModelRegistry) (model_registry.ModelRegistry, error) { return registry, nil }

	t.Cleanup(func() { model_registry.NewModelRegistry = orig })

	obj := &v1.ModelRegistry{
		ID:       1,
		Metadata: &v1.Metadata{Name: "nfs", Workspace: "default"},
		Status:   &v1.ModelRegistryStatus{Phase: v1.ModelRegistryPhaseCONNECTED},
	}

	var mu sync.Mutex

	storage := &storagemocks.MockStorage{}
	storage.On("UpdateModelRegistry", "1", mock.Anything).Run(func(args mock.Arguments) {
		mu.Lock()
		defer mu.Unlock()

		obj.Status = args.Get(1).(*v1.ModelRegistry).Status //nolint:errcheck
	}).Return(nil)

	c := &ModelRegistryController{storage: storage, inboxTimeout: 50 * time.Millisecond}

	start := time.Now()
	assert.NoError(t, c.sync(obj))
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.False(t, obj.Status.Inbox.Ready)
	assert.Contains(t, obj.Status.Inbox.Message, "did not answer")

	stuck := obj.Status.Inbox

	// While the first pass is stuck, later reconciles neither wait nor start
	// another one, and the reported status stands.
	for range 3 {
		start = time.Now()
		assert.NoError(t, c.sync(obj))
		assert.Less(t, time.Since(start), 40*time.Millisecond)
		assert.Equal(t, stuck, obj.Status.Inbox)
	}

	assert.Equal(t, int32(1), registry.ensures.Load())

	close(registry.release)
	assert.Eventually(t, func() bool {
		c.inboxMu.Lock()
		task := c.inboxTasks[1]
		c.inboxMu.Unlock()

		select {
		case <-task.done:
			return true
		default:
			return false
		}
	}, 5*time.Second, 5*time.Millisecond)

	// The finished pass is collected, and the next reconcile starts a new one.
	assert.NoError(t, c.sync(obj))
	assert.Equal(t, &v1.ModelRegistryInboxStatus{Ready: true}, obj.Status.Inbox)

	assert.NoError(t, c.sync(obj))
	assert.Equal(t, int32(2), registry.ensures.Load())
}

type blockingCleanupRegistry struct {
	*fakeInboxRegistry
	release  chan struct{}
	cleanups atomic.Int32
}

func (b *blockingCleanupRegistry) CleanupUploads(time.Time) error {
	b.cleanups.Add(1)
	<-b.release

	return nil
}

// An NFS store is cleaned on the inbox pass, never in line, so a cleanup stuck
// on a hung export is bounded like EnsureInbox is.
func TestModelRegistryController_NFSCleanupRunsOnTheInboxPass(t *testing.T) {
	mockModel := &modelregistrymocks.MockModelRegistry{}
	mockModel.On("Connect").Return(nil)
	mockModel.On("Disconnect").Return(nil)
	mockModel.On("HealthyCheck").Return(nil)
	mockModel.On("CollectUsage").Return(&model_registry.RegistryUsage{}, nil).Maybe()

	registry := &blockingCleanupRegistry{
		fakeInboxRegistry: &fakeInboxRegistry{MockModelRegistry: mockModel},
		release:           make(chan struct{}),
	}
	t.Cleanup(func() { close(registry.release) })

	orig := model_registry.NewModelRegistry
	model_registry.NewModelRegistry = func(*v1.ModelRegistry) (model_registry.ModelRegistry, error) { return registry, nil }

	t.Cleanup(func() { model_registry.NewModelRegistry = orig })

	obj := &v1.ModelRegistry{
		ID:       1,
		Metadata: &v1.Metadata{Name: "nfs", Workspace: "default"},
		Status:   &v1.ModelRegistryStatus{Phase: v1.ModelRegistryPhaseCONNECTED},
	}

	var mu sync.Mutex

	storage := &storagemocks.MockStorage{}
	storage.On("UpdateModelRegistry", "1", mock.Anything).Run(func(args mock.Arguments) {
		mu.Lock()
		defer mu.Unlock()

		obj.Status = args.Get(1).(*v1.ModelRegistry).Status //nolint:errcheck
	}).Return(nil)

	c := &ModelRegistryController{storage: storage, inboxTimeout: 50 * time.Millisecond}

	start := time.Now()
	assert.NoError(t, c.sync(obj))
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Contains(t, obj.Status.Inbox.Message, "did not answer")

	assert.NoError(t, c.sync(obj))
	assert.Equal(t, int32(1), registry.cleanups.Load())
}

// fakeUploadRegistry is a local store: uploads, no inbox.
type fakeUploadRegistry struct {
	*modelregistrymocks.MockModelRegistry
	cleanedAt []time.Time
}

func (f *fakeUploadRegistry) UploadRoot() (string, error) { return "", nil }

func (f *fakeUploadRegistry) CleanupUploads(now time.Time) error {
	f.cleanedAt = append(f.cleanedAt, now)

	return nil
}

func TestModelRegistryController_CleansLocalUploads(t *testing.T) {
	mockModel := &modelregistrymocks.MockModelRegistry{}
	mockModel.On("Connect").Return(nil)
	mockModel.On("Disconnect").Return(nil)
	mockModel.On("HealthyCheck").Return(nil)
	mockModel.On("CollectUsage").Return(&model_registry.RegistryUsage{}, nil).Maybe()

	registry := &fakeUploadRegistry{MockModelRegistry: mockModel}

	orig := model_registry.NewModelRegistry
	model_registry.NewModelRegistry = func(*v1.ModelRegistry) (model_registry.ModelRegistry, error) { return registry, nil }

	t.Cleanup(func() { model_registry.NewModelRegistry = orig })

	obj := &v1.ModelRegistry{
		ID:       1,
		Metadata: &v1.Metadata{Name: "local", Workspace: "default"},
		Status:   &v1.ModelRegistryStatus{Phase: v1.ModelRegistryPhaseCONNECTED},
	}

	storage := &storagemocks.MockStorage{}
	storage.On("UpdateModelRegistry", "1", mock.Anything).Return(nil).Maybe()

	c, err := NewModelRegistryController(&ModelRegistryControllerOption{Storage: storage})
	assert.NoError(t, err)

	later := time.Now().Add(48 * time.Hour)
	c.now = func() time.Time { return later }

	assert.NoError(t, c.sync(obj))
	assert.Equal(t, []time.Time{later}, registry.cleanedAt)
}
