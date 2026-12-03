package bentoml

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// storeWith publishes versions in order, each with its own creation time.
func storeWith(t *testing.T, versions ...string) string {
	t.Helper()

	home := t.TempDir()

	for i, version := range versions {
		src := filepath.Join(home, "src-"+version)
		writeHFSingle(t, src)
		writeFile(t, filepath.Join(src, ModelYAMLFileName),
			[]byte("name: qwen3\nversion: "+version+"\ncreation_time: \"2026-01-0"+string(rune('1'+i))+"T00:00:00.000000+00:00\"\n"))
		_, err := PublishModel(home, src, "qwen3", version, false)
		require.NoError(t, err)
	}

	return home
}

func latestOf(t *testing.T, home string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(home, "models", "qwen3", v1.LatestVersion))
	require.NoError(t, err)

	return string(data)
}

func TestDeleteModel(t *testing.T) {
	t.Run("an older version keeps latest", func(t *testing.T) {
		home := storeWith(t, "v1", "v2")
		require.NoError(t, DeleteModel(home, "qwen3", "v1"))
		assert.NoDirExists(t, filepath.Join(home, "models", "qwen3", "v1"))
		assert.Equal(t, "v2", latestOf(t, home))
	})

	t.Run("the latest version moves latest to the newest left", func(t *testing.T) {
		home := storeWith(t, "v1", "v3", "v2")
		require.NoError(t, DeleteModel(home, "qwen3", "v2"))
		assert.Equal(t, "v3", latestOf(t, home))
	})

	t.Run("latest resolves first", func(t *testing.T) {
		home := storeWith(t, "v1", "v2")
		require.NoError(t, DeleteModel(home, "qwen3", v1.LatestVersion))
		assert.NoDirExists(t, filepath.Join(home, "models", "qwen3", "v2"))
		assert.Equal(t, "v1", latestOf(t, home))

		require.NoError(t, DeleteModel(home, "Qwen3", ""))
		assert.NoDirExists(t, filepath.Join(home, "models", "qwen3"), "the last version takes the model directory")
	})

	t.Run("nothing to delete behind a missing latest", func(t *testing.T) {
		assert.NoError(t, DeleteModel(t.TempDir(), "qwen3", v1.LatestVersion))
	})

	t.Run("a missing version is not found", func(t *testing.T) {
		home := storeWith(t, "v1")
		assert.ErrorIs(t, DeleteModel(home, "qwen3", "v9"), ErrModelNotFound)
	})

	t.Run("names and versions cannot leave models/", func(t *testing.T) {
		home := storeWith(t, "v1")
		assert.ErrorIs(t, DeleteModel(home, "..", "inbox"), ErrInvalidArgument)
		assert.ErrorIs(t, DeleteModel(home, "qwen3", "../../inbox"), ErrInvalidArgument)
	})

	// Running the bentoml CLI with BENTOML_HOME at the store root left a BentoML
	// home behind; the store root must only ever hold what the platform puts there.
	t.Run("the store root gains nothing", func(t *testing.T) {
		home := storeWith(t, "v1")
		require.NoError(t, DeleteModel(home, "qwen3", "v1"))

		entries, err := os.ReadDir(home)
		require.NoError(t, err)

		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}

		assert.ElementsMatch(t, []string{"models", stagingDirName, ".neutree"}, names)
	})
}
