package controllers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/dataset/builtin"
	"github.com/neutree-ai/neutree/pkg/storage"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestSyncWorkspaceDatasetsCreatesMissingOnes(t *testing.T) {
	store := storagemocks.NewMockStorage(t)
	c := newTestWorkspaceController(store, nil)
	c.builtinDatasets = func() ([]builtin.Dataset, error) {
		return []builtin.Dataset{{Name: "present"}, {Name: "user-owned"}, {Name: "missing", DisplayName: "Missing"}}, nil
	}

	store.On("ListDataset", mock.Anything).Return([]v1.Dataset{
		{Metadata: &v1.Metadata{Name: "present"}, Spec: &v1.DatasetSpec{SourceType: v1.DatasetSourceBuiltin}},
		{Metadata: &v1.Metadata{Name: "user-owned"}, Spec: &v1.DatasetSpec{SourceType: v1.DatasetSourceAccessLog}},
	}, nil)
	store.On("CreateDataset", &v1.Dataset{
		APIVersion: "v1",
		Kind:       "Dataset",
		Metadata:   &v1.Metadata{Workspace: "test-workspace-1", Name: "missing", DisplayName: "Missing"},
		Spec:       &v1.DatasetSpec{SourceType: v1.DatasetSourceBuiltin},
	}).Return(nil).Once()

	assert.NoError(t, c.syncWorkspaceDatasets(testWorkspace(1, v1.WorkspacePhaseCREATED)))
}

func TestDeleteBuiltinDatasets(t *testing.T) {
	store := storagemocks.NewMockStorage(t)
	c := newTestWorkspaceController(store, nil)

	store.On("ListDataset", storage.ListOption{Filters: []storage.Filter{
		{Column: "metadata->workspace", Operator: "eq", Value: `"test-workspace-1"`},
		{Column: "spec->>source_type", Operator: "eq", Value: "builtin"},
	}}).Return([]v1.Dataset{{ID: 4}, {ID: 5}}, nil)
	store.On("DeleteDataset", "4").Return(nil).Once()
	store.On("DeleteDataset", "5").Return(nil).Once()

	assert.NoError(t, c.deleteBuiltinDatasets(testWorkspace(1, v1.WorkspacePhaseCREATED)))
}
