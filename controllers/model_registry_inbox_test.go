package controllers

import (
	"context"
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
	ensureErr error
	cleanups  int
}

func (f *fakeInboxRegistry) EnsureInbox() error { return f.ensureErr }

func (f *fakeInboxRegistry) CleanupInbox(time.Time) error {
	f.cleanups++

	return nil
}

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
	assert.Zero(t, registry.cleanups, "no cleanup without an inbox")

	registry.ensureErr = nil
	assert.NoError(t, c.sync(obj))

	storage.AssertNumberOfCalls(t, "UpdateModelRegistry", 2)
	assert.Equal(t, &v1.ModelRegistryInboxStatus{Ready: true}, obj.Status.Inbox)
	assert.Equal(t, 1, registry.cleanups)
}
