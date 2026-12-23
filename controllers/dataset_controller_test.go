package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/dataset/builtin"
	"github.com/neutree-ai/neutree/pkg/scheme"
	"github.com/neutree-ai/neutree/pkg/storage"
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

func TestDatasetReaderListsOnlyDatasetsWithWorkLeft(t *testing.T) {
	const deleted = "2026-12-20T10:00:00Z"

	tests := []struct {
		name      string
		status    *v1.DatasetStatus
		deletedAt string
		want      bool
	}{
		{name: "no status", want: true},
		{name: "pending", status: &v1.DatasetStatus{Phase: v1.DatasetPhasePENDING}, want: true},
		{name: "building", status: &v1.DatasetStatus{Phase: v1.DatasetPhaseBUILDING, JobID: 7}, want: true},
		{name: "ready, job to remove", status: &v1.DatasetStatus{Phase: v1.DatasetPhaseREADY, JobID: 7}, want: true},
		{name: "ready", status: &v1.DatasetStatus{Phase: v1.DatasetPhaseREADY}},
		{name: "failed before the job", status: &v1.DatasetStatus{Phase: v1.DatasetPhaseFAILED}},
		{name: "failed, job kept for its logs", status: &v1.DatasetStatus{Phase: v1.DatasetPhaseFAILED, JobID: 7}},
		{name: "cancelled", status: &v1.DatasetStatus{Phase: v1.DatasetPhaseCANCELLED}},
		{name: "ready, being deleted", status: &v1.DatasetStatus{Phase: v1.DatasetPhaseREADY}, deletedAt: deleted, want: true},
		{name: "failed, being deleted", status: &v1.DatasetStatus{Phase: v1.DatasetPhaseFAILED, JobID: 7}, deletedAt: deleted, want: true},
		{name: "deleted, row to remove", status: &v1.DatasetStatus{Phase: v1.DatasetPhaseDELETED}, deletedAt: deleted, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listed := listThrough(t, NewDatasetReader, func(list scheme.ObjectList) {
				list.(*v1.DatasetList).Items = []v1.Dataset{{ //nolint:errcheck
					ID: 5, Metadata: &v1.Metadata{DeletionTimestamp: tt.deletedAt}, Status: tt.status,
				}}
			})

			assert.Equal(t, tt.want, len(listed) == 1)
		})
	}
}

// listThrough returns what the reader lists when fill sets the stored objects.
func listThrough(
	t *testing.T, newReader func(storage.ObjectStorage, *scheme.Scheme) ObjectReader, fill func(list scheme.ObjectList),
) []scheme.Object {
	t.Helper()

	sch := scheme.NewScheme()
	require.NoError(t, v1.AddToScheme(sch))

	store := storagemocks.NewMockObjectStorage(t)
	store.On("List", mock.Anything, storage.ListOption{}).Run(func(args mock.Arguments) {
		fill(args.Get(0).(scheme.ObjectList)) //nolint:errcheck
	}).Return(nil)

	list, err := newReader(store, sch).List()
	require.NoError(t, err)

	return list.GetItems()
}
