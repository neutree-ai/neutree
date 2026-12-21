package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/dataset/builtin"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func newTestDatasetController(t *testing.T) (*DatasetController, *storagemocks.MockStorage) {
	t.Helper()

	store := storagemocks.NewMockStorage(t)
	c, err := NewDatasetController(&DatasetControllerOption{Storage: store})
	require.NoError(t, err)

	return c, store
}

// expectDatasetStatus records the next status write.
func expectDatasetStatus(store *storagemocks.MockStorage) *v1.DatasetStatus {
	written := &v1.DatasetStatus{}

	store.On("UpdateDataset", "5", mock.Anything).Run(func(args mock.Arguments) {
		*written = *args.Get(1).(*v1.Dataset).Status //nolint:errcheck
	}).Return(nil).Once()

	return written
}

func TestDatasetControllerBuiltin(t *testing.T) {
	entries, err := builtin.List()
	require.NoError(t, err)

	dataset := &v1.Dataset{
		ID:       5,
		Metadata: &v1.Metadata{Name: entries[0].Name, Workspace: "default"},
		Spec:     &v1.DatasetSpec{SourceType: v1.DatasetSourceBuiltin},
	}

	c, store := newTestDatasetController(t)
	status := expectDatasetStatus(store)
	require.NoError(t, c.Reconcile(dataset))
	assert.Equal(t, v1.DatasetPhaseREADY, status.Phase)
	assert.Equal(t, entries[0].ContentSHA256, status.ContentSHA256)
	assert.Equal(t, entries[0].ContentSize, status.ContentSize)
	assert.Equal(t, &entries[0].Summary, status.Summary)
	assert.NotEmpty(t, status.LastTransitionTime)

	// Ready is final: no further writes.
	dataset.Status = status
	require.NoError(t, c.Reconcile(dataset))

	c, store = newTestDatasetController(t)
	status = expectDatasetStatus(store)
	dataset.Metadata.Name, dataset.Status = "from-the-future", nil
	require.Error(t, c.Reconcile(dataset))
	assert.Equal(t, v1.DatasetPhasePENDING, status.Phase)
	assert.NotEmpty(t, status.ErrorMessage)
}
