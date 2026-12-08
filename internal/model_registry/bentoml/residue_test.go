package bentoml

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A forced publish that died between moving the old version aside and renaming
// the new one in leaves the backup as the only copy; cleanup puts it back.
func TestCleanupResidueRestoresOrphanedBackup(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	writeHFSingle(t, src)
	writeFile(t, filepath.Join(src, "marker"), []byte("old"))
	_, err := PublishModel(home, src, "qwen3", "v1", false)
	require.NoError(t, err)

	aside, err := moveAside(home, ModelDir(home, "qwen3", "v1"))
	require.NoError(t, err)
	require.NotEmpty(t, aside.dir)

	// Too young: the publish may still be between its two renames.
	require.NoError(t, CleanupResidue(home, time.Now()))
	assert.DirExists(t, aside.dir)
	assert.NoDirExists(t, ModelDir(home, "qwen3", "v1"))

	require.NoError(t, CleanupResidue(home, time.Now().Add(StaleBackupAge+time.Minute)))
	assert.Equal(t, "old", publishedFile(t, home, "marker"))
	assert.Equal(t, "v1", latestOf(t, home))
	assert.NoDirExists(t, aside.root)

	listed, err := ListModels(home)
	require.NoError(t, err)
	assert.Len(t, listed, 1)
}

// When the new version made it in and only the removal of the old one was cut
// short, the backup is deleted and the new version is untouched.
func TestCleanupResidueDeletesBackupOfReplacedVersion(t *testing.T) {
	home := t.TempDir()
	publishVersion(t, home, "v1", false)

	aside, err := moveAside(home, ModelDir(home, "qwen3", "v1"))
	require.NoError(t, err)

	src := filepath.Join(home, "new")
	writeHFSingle(t, src)
	writeFile(t, filepath.Join(src, "marker"), []byte("new"))
	_, err = PublishModel(home, src, "qwen3", "v1", false)
	require.NoError(t, err)

	require.NoError(t, CleanupResidue(home, time.Now().Add(StaleBackupAge+time.Minute)))
	assert.Equal(t, "new", publishedFile(t, home, "marker"))
	assert.NoDirExists(t, aside.root)
}

// A deleted version is trash, not a backup: cleanup never brings it back.
func TestCleanupResidueNeverRestoresDeletedVersion(t *testing.T) {
	home := t.TempDir()
	publishVersion(t, home, "v1", false)

	trash, err := moveToTrash(home, ModelDir(home, "qwen3", "v1"))
	require.NoError(t, err)

	require.NoError(t, CleanupResidue(home, time.Now().Add(StaleStagingAge+time.Minute)))
	assert.NoDirExists(t, trash)
	assert.NoDirExists(t, ModelDir(home, "qwen3", "v1"))
}

func TestCleanupResidueLeavesUnknownBackupLayout(t *testing.T) {
	home := t.TempDir()
	root := filepath.Join(home, stagingDirName, replacedPrefix+v7At(t, time.Now().Add(-time.Hour)))
	writeFile(t, filepath.Join(root, "Not A Name", "v1", "x"), nil)

	require.Error(t, CleanupResidue(home, time.Now()))
	assert.DirExists(t, root)

	_, err := os.Stat(filepath.Join(home, "models"))
	assert.True(t, os.IsNotExist(err))
}
