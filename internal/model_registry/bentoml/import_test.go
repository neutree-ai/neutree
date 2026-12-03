package bentoml

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/pgzip"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestValidateNameVersionRejectsPathTricks(t *testing.T) {
	for _, version := range []string{"", "../x", "..", ".", "a/b", `a\b`, "x/../y", "latest", "LATEST", " v1", "a:b"} {
		_, _, err := ValidateNameVersion("qwen3", version)
		assert.ErrorIs(t, err, ErrInvalidArgument, "version %q", version)
	}

	for _, version := range []string{"v1", "V1.2", "2026-11-30", "abc_def"} {
		_, _, err := ValidateNameVersion("qwen3", version)
		assert.NoError(t, err, "version %q", version)
	}

	_, _, err := ValidateNameVersion("../qwen", "v1")
	assert.ErrorIs(t, err, ErrInvalidArgument)
}

// packed returns a pushed archive of a small model whose marker file holds marker.
func packed(t *testing.T, version, marker string) []byte {
	t.Helper()

	src := t.TempDir()
	writeHFSingle(t, src)
	writeFile(t, filepath.Join(src, "marker"), []byte(marker))

	archive, err := CreateArchiveWithProgress(src, "qwen3", version, nil)
	require.NoError(t, err)

	defer os.Remove(archive)

	data, err := os.ReadFile(archive)
	require.NoError(t, err)

	return data
}

func pushVersion(t *testing.T, home, version string, force bool) {
	t.Helper()
	require.NoError(t, ImportModel(home, bytes.NewReader(packed(t, version, version)), "qwen3", version, force, nil))
}

func markerOf(t *testing.T, home, version string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(home, "models", "qwen3", version, "marker"))
	require.NoError(t, err)

	return string(data)
}

func TestImportModelRefusesAnExistingVersion(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, ImportModel(home, bytes.NewReader(packed(t, "v1", "old")), "qwen3", "v1", false, nil))

	err := ImportModel(home, bytes.NewReader(packed(t, "v1", "new")), "qwen3", "v1", false, nil)
	require.ErrorIs(t, err, ErrModelExists)
	assert.Equal(t, "old", markerOf(t, home, "v1"))

	require.NoError(t, ImportModel(home, bytes.NewReader(packed(t, "v1", "new")), "qwen3", "v1", true, nil))
	assert.Equal(t, "new", markerOf(t, home, "v1"))
}

func TestImportModelRejectsTraversalVersion(t *testing.T) {
	home := t.TempDir()

	var buf bytes.Buffer
	gz := pgzip.NewWriter(&buf)
	require.NoError(t, gz.Close())

	for _, version := range []string{"../x", "../../etc", "a/b", "LATEST"} {
		err := ImportModel(home, bytes.NewReader(buf.Bytes()), "qwen3", version, false, nil)
		require.ErrorIs(t, err, ErrInvalidArgument, version)
	}

	entries, err := os.ReadDir(home)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing may be written for a rejected version")
}

func TestImportModelForceFailureKeepsOldVersion(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, ImportModel(home, bytes.NewReader(packed(t, "v1", "old")), "qwen3", "v1", false, nil))

	// The new archive cut in half: the extraction fails.
	data := packed(t, "v1", "new")
	err := ImportModel(home, bytes.NewReader(data[:len(data)/2]), "qwen3", "v1", true, nil)
	require.Error(t, err)

	assert.Equal(t, "old", markerOf(t, home, "v1"))

	entries, err := os.ReadDir(filepath.Join(home, "models", "qwen3"))
	require.NoError(t, err)

	for _, e := range entries {
		assert.NotRegexp(t, `^\.tmp-`, e.Name(), "the failed extraction is removed")
	}
}

func TestImportModelLatest(t *testing.T) {
	t.Run("new version moves latest", func(t *testing.T) {
		home := t.TempDir()
		pushVersion(t, home, "v1", false)
		pushVersion(t, home, "v2", false)
		assert.Equal(t, "v2", latestOf(t, home))

		// A forced push of a version that did not exist is still new.
		pushVersion(t, home, "v3", true)
		assert.Equal(t, "v3", latestOf(t, home))
	})

	t.Run("replacing the latest version keeps latest on it", func(t *testing.T) {
		home := t.TempDir()
		pushVersion(t, home, "v1", false)
		pushVersion(t, home, "v2", false)
		pushVersion(t, home, "v2", true)
		assert.Equal(t, "v2", latestOf(t, home))
	})

	t.Run("replacing an older version leaves latest alone", func(t *testing.T) {
		home := t.TempDir()
		pushVersion(t, home, "v1", false)
		pushVersion(t, home, "v2", false)
		pushVersion(t, home, "v1", true)
		assert.Equal(t, "v2", latestOf(t, home))
	})

	t.Run("missing latest is set", func(t *testing.T) {
		home := t.TempDir()
		pushVersion(t, home, "v1", false)
		pushVersion(t, home, "v2", false)
		require.NoError(t, os.Remove(filepath.Join(home, "models", "qwen3", v1.LatestVersion)))

		pushVersion(t, home, "v1", true)
		assert.Equal(t, "v1", latestOf(t, home))
	})
}
