package proxies

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
	storageMocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestValidateWorkspaceDeletionCountsUserDatasets(t *testing.T) {
	accessLog := &v1.DatasetSpec{SourceType: v1.DatasetSourceAccessLog}

	tests := []struct {
		name    string
		dataset v1.Dataset
		blocks  bool
	}{
		{name: "built-in", dataset: v1.Dataset{Spec: &v1.DatasetSpec{SourceType: v1.DatasetSourceBuiltin}}},
		{name: "being deleted", dataset: v1.Dataset{Spec: accessLog, Metadata: &v1.Metadata{DeletionTimestamp: "2026-12-21T00:00:00Z"}}},
		{name: "finished", dataset: v1.Dataset{Spec: accessLog, Status: &v1.DatasetStatus{Phase: v1.DatasetPhaseFAILED}}, blocks: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := storageMocks.NewMockStorage(t)
			store.On("Count", mock.Anything, mock.Anything).Return(0, nil)
			store.On("ListModelRegistry", mock.Anything).Return([]v1.ModelRegistry{}, nil)
			store.On("ListJob", mock.Anything).Return([]v1.Job{}, nil)
			store.On("ListBenchmark", mock.Anything).Return([]v1.Benchmark{}, nil)
			store.On("ListDataset", storage.ListOption{
				Filters: []storage.Filter{{Column: "metadata->>workspace", Operator: "eq", Value: "default"}},
			}).Return([]v1.Dataset{tt.dataset}, nil)

			err := validateWorkspaceDeletion(store)("default", "default")

			if tt.blocks {
				assert.ErrorContains(t, err, storage.DATASET_TABLE+": 1")
				return
			}

			assert.NoError(t, err)
		})
	}
}
