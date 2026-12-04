package model_registry_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
	"github.com/neutree-ai/neutree/internal/model_registry/mocks"
)

type generationRegistry struct {
	*mocks.MockModelRegistry
	generation string
}

func (g *generationRegistry) StoreGeneration() (string, error) { return g.generation, nil }

// Fresh counters are measured again as soon as the store's marker moves, and
// not otherwise.
func TestStatsAggregator_RefreshesWhenTheStoreChanged(t *testing.T) {
	mock := &mocks.MockModelRegistry{}
	mock.On("CollectUsage").Return(&model_registry.RegistryUsage{ModelCount: 1}, nil)

	registry := &generationRegistry{MockModelRegistry: mock, generation: "g1"}
	aggregator := model_registry.StatsAggregator{StaleAfter: time.Hour}

	stats, refreshed := aggregator.Refresh(registry, nil, "r")
	require.True(t, refreshed)
	assert.Equal(t, "g1", stats.Generation)

	stats, refreshed = aggregator.Refresh(registry, stats, "r")
	assert.False(t, refreshed)

	registry.generation = "g2"
	stats, refreshed = aggregator.Refresh(registry, stats, "r")
	assert.True(t, refreshed)
	assert.Equal(t, "g2", stats.Generation)

	mock.AssertNumberOfCalls(t, "CollectUsage", 2)
}

// Registries without a marker keep the time-based refresh only.
func TestStatsAggregator_NoGenerationKeepsThrottle(t *testing.T) {
	mock := &mocks.MockModelRegistry{}
	mock.On("CollectUsage").Return(&model_registry.RegistryUsage{ModelCount: 1}, nil)

	aggregator := model_registry.StatsAggregator{StaleAfter: time.Hour}
	stats, _ := aggregator.Refresh(mock, nil, "r")
	_, refreshed := aggregator.Refresh(mock, stats, "r")

	assert.False(t, refreshed)
	assert.Empty(t, stats.Generation)
}

// End to end on a real store: publish and delete both move the marker the
// file-based registry reports.
func TestFileRegistryGenerationFollowsPublishAndDelete(t *testing.T) {
	home := t.TempDir()

	registry, err := model_registry.NewModelRegistry(&v1.ModelRegistry{
		Metadata: &v1.Metadata{Name: "local"},
		Spec:     &v1.ModelRegistrySpec{Type: v1.BentoMLModelRegistryType, Url: "file://" + home},
	})
	require.NoError(t, err)

	reporter, ok := registry.(model_registry.GenerationReporter)
	require.True(t, ok)

	initial, err := reporter.StoreGeneration()
	require.NoError(t, err)
	assert.Empty(t, initial)

	src := filepath.Join(home, "src")
	require.NoError(t, os.MkdirAll(src, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "m.gguf"), []byte("GGUF"), 0o644))

	archive, err := bentoml.CreateArchiveWithProgress(src, "m", "v1", nil)
	require.NoError(t, err)

	defer os.Remove(archive)

	f, err := os.Open(archive)
	require.NoError(t, err)

	defer f.Close()

	require.NoError(t, registry.ImportModel(f, "m", "v1", false, nil))

	published, err := reporter.StoreGeneration()
	require.NoError(t, err)
	assert.NotEmpty(t, published)

	require.NoError(t, registry.DeleteModel("m", "v1"))

	deleted, err := reporter.StoreGeneration()
	require.NoError(t, err)
	assert.NotEqual(t, published, deleted)

	assert.ErrorIs(t, registry.DeleteModel("m", "v1"), model_registry.ErrNotFound)
}
