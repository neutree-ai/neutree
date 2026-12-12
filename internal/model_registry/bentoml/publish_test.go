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

func TestPublishModel(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "inbox", "qwen")
	writeHFSingle(t, src)

	meta, err := PublishModel(home, src, "Qwen3", "V1", false)
	require.NoError(t, err)
	assert.Equal(t, "Qwen3", meta.Name)
	assert.NotEmpty(t, meta.CreationTime)
	assert.NotEmpty(t, meta.Size)

	assert.NoDirExists(t, src)
	assert.FileExists(t, filepath.Join(home, "models", "qwen3", "v1", singleSafetensors))

	latest, err := os.ReadFile(filepath.Join(home, "models", "qwen3", v1.LatestVersion))
	require.NoError(t, err)
	assert.Equal(t, "v1", string(latest))

	detail, err := GetModelDetail(home, "qwen3", v1.LatestVersion)
	require.NoError(t, err)
	assert.Equal(t, "V1", detail.Version)

	listed, err := ListModels(home)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "qwen3:v1", listed[0].Tag)

	// Only latest is left beside the version: the temp file was renamed over it.
	entries, err := os.ReadDir(filepath.Join(home, "models", "qwen3"))
	require.NoError(t, err)
	assert.Len(t, entries, 2)
}

func TestPublishModelNeverOverwrites(t *testing.T) {
	home := t.TempDir()

	first := filepath.Join(home, "a")
	writeHFSingle(t, first)
	_, err := PublishModel(home, first, "qwen3", "v1", false)
	require.NoError(t, err)

	second := filepath.Join(home, "b")
	writeHFSingle(t, second)
	writeFile(t, filepath.Join(second, "marker"), []byte("second"))

	_, err = PublishModel(home, second, "qwen3", "v1", false)
	require.ErrorIs(t, err, ErrModelExists)

	// The loser is left as it was, without a model.yaml it did not have.
	assert.FileExists(t, filepath.Join(second, "marker"))
	assert.NoFileExists(t, filepath.Join(second, ModelYAMLFileName))
	assert.NoFileExists(t, filepath.Join(home, "models", "qwen3", "v1", "marker"))
}

func TestPublishModelCompletesExistingModelYAML(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	writeHFSingle(t, src)
	writeFile(t, filepath.Join(src, ModelYAMLFileName),
		[]byte("name: other\nversion: v9\nsize: 1GB\ncreation_time: \"2020-01-01T00:00:00.000000+00:00\"\nlabels:\n  team: a\n"))

	meta, err := PublishModel(home, src, "qwen3", "v1", false)
	require.NoError(t, err)
	assert.Equal(t, "qwen3", meta.Name)
	assert.Equal(t, "v1", meta.Version)
	assert.Equal(t, "1GB", meta.Size)
	assert.Equal(t, "2020-01-01T00:00:00.000000+00:00", meta.CreationTime)
	assert.Equal(t, "a", meta.Labels["team"])
}

func TestImportModelArchive(t *testing.T) {
	src := t.TempDir()
	writeHFSingle(t, src)

	archive, err := CreateArchiveWithProgress(src, "qwen3", "v1", nil)
	require.NoError(t, err)

	defer os.Remove(archive)

	data, err := os.ReadFile(archive)
	require.NoError(t, err)

	home := t.TempDir()
	require.NoError(t, ImportModel(home, bytes.NewReader(data), "qwen3", "v1", false, nil))

	packed, err := GetModelDetail(home, "qwen3", "v1")
	require.NoError(t, err)

	// A second push of the same version is refused, not a replacement.
	err = ImportModel(home, bytes.NewReader(data), "qwen3", "v1", false, nil)
	require.ErrorIs(t, err, ErrModelExists)

	again, err := GetModelDetail(home, "qwen3", "v1")
	require.NoError(t, err)
	assert.Equal(t, packed.CreationTime, again.CreationTime)

	// Staging sits outside models/ and is cleaned up.
	entries, err := os.ReadDir(filepath.Join(home, stagingDirName))
	require.NoError(t, err)
	assert.Empty(t, entries)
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

// A half-extracted push must never be listed.
func TestListModelsIgnoresStaging(t *testing.T) {
	home := t.TempDir()
	staged := filepath.Join(home, stagingDirName, stagingPrefix+"1")
	writeHFSingle(t, staged)
	writeFile(t, filepath.Join(staged, ModelYAMLFileName), []byte("name: qwen3\nversion: v1\n"))

	listed, err := ListModels(home)
	require.NoError(t, err)
	assert.Empty(t, listed)
}

func publishedFile(t *testing.T, home, name string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(home, "models", "qwen3", "v1", name))
	require.NoError(t, err)

	return string(data)
}

func TestPublishModelRemovesCache(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	writeHFSingle(t, src)
	writeFile(t, filepath.Join(src, ".cache", "huggingface", "x.lock"), nil)

	_, err := PublishModel(home, src, "qwen3", "v1", false)
	require.NoError(t, err)
	assert.NoDirExists(t, filepath.Join(home, "models", "qwen3", "v1", ".cache"))
}

func TestPublishModelForceReplaces(t *testing.T) {
	home := t.TempDir()

	first := filepath.Join(home, "a")
	writeHFSingle(t, first)
	writeFile(t, filepath.Join(first, "marker"), []byte("old"))
	_, err := PublishModel(home, first, "qwen3", "v1", false)
	require.NoError(t, err)

	second := filepath.Join(home, "b")
	writeHFSingle(t, second)
	writeFile(t, filepath.Join(second, "marker"), []byte("new"))
	_, err = PublishModel(home, second, "qwen3", "v1", true)
	require.NoError(t, err)

	assert.Equal(t, "new", publishedFile(t, home, "marker"))

	// The replaced version is gone, not parked where ListModels could see it.
	listed, err := ListModels(home)
	require.NoError(t, err)
	assert.Len(t, listed, 1)

	staged, err := os.ReadDir(filepath.Join(home, stagingDirName))
	require.NoError(t, err)
	assert.Empty(t, staged)
}

// A forced upload that fails midway must not cost the version it would replace.
func TestImportModelForceFailureKeepsOldVersion(t *testing.T) {
	src := t.TempDir()
	writeHFSingle(t, src)
	writeFile(t, filepath.Join(src, "marker"), []byte("old"))

	archive, err := CreateArchiveWithProgress(src, "qwen3", "v1", nil)
	require.NoError(t, err)

	defer os.Remove(archive)

	data, err := os.ReadFile(archive)
	require.NoError(t, err)

	home := t.TempDir()
	require.NoError(t, ImportModel(home, bytes.NewReader(data), "qwen3", "v1", false, nil))

	// Same archive cut in half: the extraction fails.
	err = ImportModel(home, bytes.NewReader(data[:len(data)/2]), "qwen3", "v1", true, nil)
	require.Error(t, err)

	assert.Equal(t, "old", publishedFile(t, home, "marker"))

	_, err = GetModelDetail(home, "qwen3", "latest")
	require.NoError(t, err)

	staged, err := os.ReadDir(filepath.Join(home, stagingDirName))
	require.NoError(t, err)
	assert.Empty(t, staged)
}

// When the swap itself fails, the old version stays where it was and the
// source keeps its own model.yaml state.
func TestPublishModelForceFailureLeavesOldVersion(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	home := t.TempDir()

	first := filepath.Join(home, "a")
	writeHFSingle(t, first)
	writeFile(t, filepath.Join(first, "marker"), []byte("old"))
	_, err := PublishModel(home, first, "qwen3", "v1", false)
	require.NoError(t, err)

	second := filepath.Join(home, "b")
	writeHFSingle(t, second)

	modelDir := filepath.Join(home, "models", "qwen3")
	require.NoError(t, os.Chmod(modelDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(modelDir, 0o755) })

	_, err = PublishModel(home, second, "qwen3", "v1", true)
	require.Error(t, err)

	require.NoError(t, os.Chmod(modelDir, 0o755))
	assert.Equal(t, "old", publishedFile(t, home, "marker"))
	assert.NoFileExists(t, filepath.Join(second, ModelYAMLFileName))
}

func publishVersion(t *testing.T, home, version string, force bool) {
	t.Helper()

	src := filepath.Join(home, "src-"+version)
	writeHFSingle(t, src)
	_, err := PublishModel(home, src, "qwen3", version, force)
	require.NoError(t, err)
}

func TestPublishModelLatest(t *testing.T) {
	t.Run("new version moves latest", func(t *testing.T) {
		home := t.TempDir()
		publishVersion(t, home, "v1", false)
		publishVersion(t, home, "v2", false)
		assert.Equal(t, "v2", latestOf(t, home))

		// A forced publish of a version that did not exist is still new.
		publishVersion(t, home, "v3", true)
		assert.Equal(t, "v3", latestOf(t, home))
	})

	t.Run("replacing the latest version keeps latest on it", func(t *testing.T) {
		home := t.TempDir()
		publishVersion(t, home, "v1", false)
		publishVersion(t, home, "v2", false)
		publishVersion(t, home, "v2", true)
		assert.Equal(t, "v2", latestOf(t, home))
	})

	t.Run("replacing an older version leaves latest alone", func(t *testing.T) {
		home := t.TempDir()
		publishVersion(t, home, "v1", false)
		publishVersion(t, home, "v2", false)
		publishVersion(t, home, "v1", true)
		assert.Equal(t, "v2", latestOf(t, home))
	})

	t.Run("missing latest is set", func(t *testing.T) {
		home := t.TempDir()
		publishVersion(t, home, "v1", false)
		publishVersion(t, home, "v2", false)
		require.NoError(t, os.Remove(filepath.Join(home, "models", "qwen3", v1.LatestVersion)))

		publishVersion(t, home, "v1", true)
		assert.Equal(t, "v1", latestOf(t, home))
	})
}

func checksumOf(t *testing.T, dir string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(dir, checksumRelPath(ModelYAMLFileName)))
	require.NoError(t, err)

	return string(data)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)

	return data
}

// A directory taken from a packed model carries a checksum for model.yaml; a
// rewritten model.yaml must not fail the downloader's verification.
func TestPublishModelKeepsModelYAMLChecksum(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	writeHFSingle(t, src)

	oldYAML := []byte("name: other\nversion: v9\n")
	writeFile(t, filepath.Join(src, ModelYAMLFileName), oldYAML)
	writeFile(t, filepath.Join(src, checksumRelPath(ModelYAMLFileName)), checksumRecordJSON(oldYAML))

	_, err := PublishModel(home, src, "qwen3", "v1", false)
	require.NoError(t, err)

	published := ModelDir(home, "qwen3", "v1")
	assert.Equal(t, string(checksumRecordJSON(readFile(t, filepath.Join(published, ModelYAMLFileName)))),
		checksumOf(t, published))
}

// Without a checksum record none is invented: the downloader skips files that
// have none.
func TestPublishModelDoesNotCreateChecksum(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	writeHFSingle(t, src)

	_, err := PublishModel(home, src, "qwen3", "v1", false)
	require.NoError(t, err)
	assert.NoDirExists(t, filepath.Join(ModelDir(home, "qwen3", "v1"), ".neutree"))
}

func TestPublishModelFailureRestoresModelYAMLChecksum(t *testing.T) {
	home := t.TempDir()
	publishVersion(t, home, "v1", false)

	src := filepath.Join(home, "src")
	writeHFSingle(t, src)

	oldYAML := []byte("name: other\nversion: v9\n")
	oldSum := checksumRecordJSON(oldYAML)
	writeFile(t, filepath.Join(src, ModelYAMLFileName), oldYAML)
	writeFile(t, filepath.Join(src, checksumRelPath(ModelYAMLFileName)), oldSum)

	_, err := PublishModel(home, src, "qwen3", "v1", false)
	require.ErrorIs(t, err, ErrModelExists)

	assert.Equal(t, oldYAML, readFile(t, filepath.Join(src, ModelYAMLFileName)))
	assert.Equal(t, string(oldSum), checksumOf(t, src))
}

// A pushed archive's model.yaml is already complete, so publishing leaves it
// byte for byte as packed and its checksum stays valid.
func TestImportModelArchiveKeepsPackedModelYAML(t *testing.T) {
	src := t.TempDir()
	writeHFSingle(t, src)

	archive, err := CreateArchiveWithProgress(src, "qwen3", "v1", nil)
	require.NoError(t, err)

	defer os.Remove(archive)

	data, err := os.ReadFile(archive)
	require.NoError(t, err)

	home := t.TempDir()
	require.NoError(t, ImportModel(home, bytes.NewReader(data), "qwen3", "v1", false, nil))

	unpacked := t.TempDir()
	require.NoError(t, untarGzFromReader(bytes.NewReader(data), unpacked, nil))

	published := ModelDir(home, "qwen3", "v1")
	assert.Equal(t, readFile(t, filepath.Join(unpacked, ModelYAMLFileName)),
		readFile(t, filepath.Join(published, ModelYAMLFileName)))
	assert.Equal(t, string(checksumRecordJSON(readFile(t, filepath.Join(published, ModelYAMLFileName)))),
		checksumOf(t, published))
}

// An operator's directory that others can already read is not chmodded: under
// root_squash the server could write it but not change its mode.
func TestPublishModelLeavesReadableDirModeAlone(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	writeHFSingle(t, src)
	require.NoError(t, os.Chmod(src, 0o775))

	_, err := PublishModel(home, src, "qwen3", "v1", false)
	require.NoError(t, err)

	info, err := os.Stat(ModelDir(home, "qwen3", "v1"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o775), info.Mode().Perm())
}

// Upload staging is created 0700; publishing opens it to readers.
func TestPublishModelOpensPrivateDir(t *testing.T) {
	home := t.TempDir()
	src := filepath.Join(home, "src")
	writeHFSingle(t, src)
	require.NoError(t, os.Chmod(src, 0o700))

	_, err := PublishModel(home, src, "qwen3", "v1", false)
	require.NoError(t, err)

	info, err := os.Stat(ModelDir(home, "qwen3", "v1"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}
