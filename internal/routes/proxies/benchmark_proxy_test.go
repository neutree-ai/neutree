package proxies

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/storage"
	storageMocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestValidateWorkspaceDeletionCountsActiveBenchmarks(t *testing.T) {
	tests := []struct {
		name      string
		benchmark v1.Benchmark
		blocks    bool
	}{
		{name: "new", blocks: true},
		{name: "running", benchmark: v1.Benchmark{Status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseRUNNING}}, blocks: true},
		{name: "finished", benchmark: v1.Benchmark{Status: &v1.BenchmarkStatus{Phase: v1.BenchmarkPhaseFAILED}}},
		{name: "being deleted", benchmark: v1.Benchmark{Metadata: &v1.Metadata{DeletionTimestamp: "2026-12-22T00:00:00Z"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := storageMocks.NewMockStorage(t)
			store.On("Count", mock.Anything, mock.Anything).Return(0, nil)
			store.On("ListModelRegistry", mock.Anything).Return([]v1.ModelRegistry{}, nil)
			store.On("ListJob", mock.Anything).Return([]v1.Job{}, nil)
			store.On("ListDataset", mock.Anything).Return([]v1.Dataset{}, nil)
			store.On("ListBenchmark", storage.ListOption{
				Filters: []storage.Filter{{Column: "metadata->>workspace", Operator: "eq", Value: "default"}},
			}).Return([]v1.Benchmark{tt.benchmark}, nil)

			err := validateWorkspaceDeletion(store)("default", "default")

			if tt.blocks {
				assert.ErrorContains(t, err, storage.BENCHMARK_TABLE+": 1")
				return
			}

			assert.NoError(t, err)
		})
	}
}
