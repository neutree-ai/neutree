package bentoml

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateUploadFiles(t *testing.T) {
	ok := [][]UploadFile{
		{{Path: "config.json", Size: 2}},
		{{Path: "sub/dir/a.bin", Size: 0}, {Path: "sub/b.bin", Size: 1}},
		{{Path: ".gitattributes", Size: 1}},
	}
	for _, files := range ok {
		assert.NoError(t, ValidateUploadFiles(files), files)
	}

	bad := map[string][]UploadFile{
		"empty":            {},
		"absolute":         {{Path: "/etc/passwd"}},
		"parent":           {{Path: "../x"}},
		"parent inside":    {{Path: "a/../../x"}},
		"not clean":        {{Path: "a//b"}},
		"dot prefix":       {{Path: "./a"}},
		"trailing slash":   {{Path: "a/"}},
		"dot":              {{Path: "."}},
		"backslash":        {{Path: `a\b`}},
		"nul":              {{Path: "a\x00b"}},
		"checksum dir":     {{Path: ".neutree/checksums/a.json"}},
		"hf cache":         {{Path: ".cache/huggingface/x"}},
		"negative size":    {{Path: "a", Size: -1}},
		"duplicate":        {{Path: "a"}, {Path: "a"}},
		"file used as dir": {{Path: "a"}, {Path: "a/b"}},
	}
	for name, files := range bad {
		err := ValidateUploadFiles(files)
		assert.ErrorIs(t, err, ErrInvalidArgument, name)
	}
}

func TestOpenUploadSession_RejectsNonUUID(t *testing.T) {
	home := t.TempDir()

	for _, id := range []string{"", "../models", "x", "0190A7E2-0000-7000-8000-000000000000"} {
		_, err := OpenUploadSession(home, id)
		assert.ErrorIs(t, err, ErrUploadNotFound, id)
	}
}

// uploadModel is a small but valid safetensors model directory.
func uploadModel(t *testing.T) map[string][]byte {
	t.Helper()

	weights := safetensorsBytes(t, 3<<20)
	rand.New(rand.NewSource(1)).Read(weights[len(weights)-(3<<20):])

	return map[string][]byte{
		"config.json":           []byte(`{"model_type":"qwen3"}`),
		"tokenizer_config.json": []byte(`{}`),
		"model.safetensors":     weights,
		"extra/notes.txt":       {},
	}
}

func manifestOf(files map[string][]byte, name, version string, force bool) UploadManifest {
	m := UploadManifest{Workspace: "default", Registry: "r", Name: name, Version: version, Force: force}
	for p, data := range files {
		m.Files = append(m.Files, UploadFile{Path: p, Size: int64(len(data))})
	}

	return m
}

// writeAll uploads every file whole, as one tus PATCH each.
func writeAll(t *testing.T, s *UploadSession, files map[string][]byte) {
	t.Helper()

	for i, f := range s.Manifest.Files {
		require.NoError(t, s.CreateFile(i))

		n, err := s.WriteAt(i, 0, bytes.NewReader(files[f.Path]))
		require.NoError(t, err)
		require.Equal(t, f.Size, n)
	}
}

func readChecksum(t *testing.T, modelDir, rel string) string {
	t.Helper()

	data, err := os.ReadFile(filepath.Join(modelDir, checksumRelPath(rel)))
	require.NoError(t, err)

	var record checksumRecord
	require.NoError(t, json.Unmarshal(data, &record))
	assert.Equal(t, "sha256", record.Algorithm)

	return record.Hash
}

func sha(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

func TestUploadSession_CompletePublishes(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)

	s, err := CreateUploadSession(home, manifestOf(files, "Qwen", "V1", false))
	require.NoError(t, err)
	assert.Equal(t, "qwen", s.Manifest.Name)
	assert.Equal(t, "v1", s.Manifest.Version)

	writeAll(t, s, files)

	reopened, err := OpenUploadSession(home, s.Manifest.ID)
	require.NoError(t, err)

	result, err := complete(reopened, false)
	require.NoError(t, err)
	assert.Equal(t, "qwen", result.Model.Name)
	assert.Empty(t, result.Rehashed)

	modelDir := ModelDir(home, "qwen", "v1")
	for p, data := range files {
		got, err := os.ReadFile(filepath.Join(modelDir, p))
		require.NoError(t, err)
		assert.Equal(t, data, got, p)
		assert.Equal(t, sha(data), readChecksum(t, modelDir, p), p)
	}

	// The session stays as a record of the result until cleanup.
	done, err := OpenUploadSession(home, s.Manifest.ID)
	require.NoError(t, err)
	assert.True(t, done.Published())
	assert.NoDirExists(t, filepath.Join(done.dir, uploadStateDir))

	rec, err := done.Completion()
	require.NoError(t, err)
	assert.Equal(t, UploadPhaseCompleted, rec.Phase)
	assert.NotNil(t, rec.FinishedAt)
	assert.Nil(t, rec.Failure)

	_, err = CreateUploadSession(home, manifestOf(files, "qwen", "v1", false))
	assert.ErrorIs(t, err, ErrModelExists)
}

// complete runs a whole complete the way the API does, recording a failure.
func complete(s *UploadSession, force bool) (*UploadResult, error) {
	c, err := s.BeginComplete("test/1", force)
	if err != nil {
		return nil, err
	}

	result, err := c.Run(context.Background(), nil)
	if err != nil {
		c.Fail(UploadFailure{Reason: "failed", Message: err.Error()})
	}

	return result, err
}

func TestUploadSession_ForceReplaces(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)

	first, err := CreateUploadSession(home, manifestOf(files, "qwen", "v1", false))
	require.NoError(t, err)
	writeAll(t, first, files)

	// A second session for the same version, started before the first finished.
	files["config.json"] = []byte(`{"model_type":"qwen3","replaced":true}`)
	second, err := CreateUploadSession(home, manifestOf(files, "qwen", "v1", false))
	require.NoError(t, err)
	writeAll(t, second, files)

	// Begun before the first one published, so only the publish itself refuses.
	secondRun, err := second.BeginComplete("test/1", false)
	require.NoError(t, err)

	_, err = complete(first, false)
	require.NoError(t, err)

	_, err = secondRun.Run(context.Background(), nil)
	assert.ErrorIs(t, err, ErrModelExists, "the version appeared meanwhile")

	reopened, err := OpenUploadSession(home, second.Manifest.ID)
	require.NoError(t, err, "a failed complete keeps the session")

	_, err = reopened.BeginComplete("test/1", false)
	assert.ErrorIs(t, err, ErrModelExists, "refused up front once the version exists")

	_, err = complete(reopened, true)
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(ModelDir(home, "qwen", "v1"), "config.json"))
	require.NoError(t, err)
	assert.Contains(t, string(got), "replaced")
}

// A PATCH cut short leaves the file and its hash at the same offset; the next
// one continues both.
func TestUploadSession_ResumeKeepsStreamingHash(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)
	data := files["model.safetensors"]

	s, err := CreateUploadSession(home, manifestOf(map[string][]byte{"model.safetensors": data}, "m", "v1", false))
	require.NoError(t, err)
	require.NoError(t, s.CreateFile(0))

	cut := int64(len(data)/2 + 12345)
	n, err := s.WriteAt(0, 0, io.LimitReader(bytes.NewReader(data), cut))
	require.NoError(t, err)
	require.Equal(t, cut, n)

	offset, created, err := s.FileOffset(0)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, cut, offset)

	_, err = s.BeginComplete("test/1", false)
	assert.ErrorIs(t, err, ErrUploadIncomplete)

	_, err = s.WriteAt(0, offset, bytes.NewReader(data[offset:]))
	require.NoError(t, err)

	sum, rehashed, err := s.fileSum(context.Background(), 0, int64(len(data)), nil)
	require.NoError(t, err)
	assert.False(t, rehashed, "the saved state covers the whole file")
	assert.Equal(t, sha(data), sum)
}

// Hash state that is gone or does not end where the write starts is dropped,
// and Complete reads the file back instead.
func TestUploadSession_LostHashIsRecomputed(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)
	data := files["model.safetensors"]

	s, err := CreateUploadSession(home, manifestOf(files, "m", "v1", false))
	require.NoError(t, err)
	writeAll(t, s, files)

	index, ok := s.FileIndex("model.safetensors")
	require.True(t, ok)

	// As if the server died after writing the data but before saving the state:
	// rewrite the tail with no state that ends there.
	require.NoError(t, os.Remove(s.hashStatePath(index)))
	half := int64(len(data) / 2)
	_, err = s.WriteAt(index, half, bytes.NewReader(data[half:]))
	require.NoError(t, err)
	assert.NoFileExists(t, s.hashStatePath(index), "a write that cannot continue the hash leaves none")

	result, err := complete(s, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"model.safetensors"}, result.Rehashed)
	assert.Equal(t, sha(data), readChecksum(t, ModelDir(home, "m", "v1"), "model.safetensors"))
}

// Writes land at the offset given, never appended, so re-sending a range
// cannot duplicate it.
func TestUploadSession_WriteAtOverwritesRange(t *testing.T) {
	home := t.TempDir()

	s, err := CreateUploadSession(home, UploadManifest{Name: "m", Version: "v1", Files: []UploadFile{{Path: "a.bin", Size: 6}}})
	require.NoError(t, err)
	require.NoError(t, s.CreateFile(0))

	_, err = s.WriteAt(0, 0, bytes.NewReader([]byte("abcd")))
	require.NoError(t, err)
	_, err = s.WriteAt(0, 2, bytes.NewReader([]byte("CDEF")))
	require.NoError(t, err)

	got, err := os.ReadFile(s.dataPath("a.bin"))
	require.NoError(t, err)
	assert.Equal(t, "abCDEF", string(got))

	sum, rehashed, err := s.fileSum(context.Background(), 0, 6, nil)
	require.NoError(t, err)
	assert.True(t, rehashed)
	assert.Equal(t, sha([]byte("abCDEF")), sum)
}

func TestUploadSession_CreateFileOnce(t *testing.T) {
	home := t.TempDir()

	s, err := CreateUploadSession(home, UploadManifest{Name: "m", Version: "v1", Files: []UploadFile{{Path: "d/a.bin", Size: 1}}})
	require.NoError(t, err)

	require.NoError(t, s.CreateFile(0))
	assert.ErrorIs(t, s.CreateFile(0), ErrUploadFileExists)
	assert.ErrorIs(t, s.CreateFile(1), ErrUploadNotFound)
}

func TestUploadSession_CheckFailedKeepsSession(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)
	files["config.json"] = []byte(`{not json`)

	s, err := CreateUploadSession(home, manifestOf(files, "m", "v1", false))
	require.NoError(t, err)
	writeAll(t, s, files)

	_, err = complete(s, false)

	var checkErr *CheckFailedError
	require.ErrorAs(t, err, &checkErr)
	assert.NoDirExists(t, ModelDir(home, "m", "v1"))

	reopened, err := OpenUploadSession(home, s.Manifest.ID)
	require.NoError(t, err)

	rec, err := reopened.Completion()
	require.NoError(t, err)
	assert.Equal(t, UploadPhaseFailed, rec.Phase)
	assert.Equal(t, CompleteStepChecking, rec.Step, "the step it failed at")
	assert.NotEmpty(t, rec.Failure.Message)
}

func TestUploadSession_Delete(t *testing.T) {
	home := t.TempDir()

	s, err := CreateUploadSession(home, UploadManifest{Name: "m", Version: "v1", Files: []UploadFile{{Path: "a.bin", Size: 1}}})
	require.NoError(t, err)
	require.NoError(t, s.CreateFile(0))

	require.NoError(t, s.Delete())
	assert.NoDirExists(t, s.dir)

	entries, err := os.ReadDir(filepath.Join(home, stagingDirName))
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is left in .staging")

	assert.ErrorIs(t, s.Delete(), ErrUploadNotFound)
}

// names lists every path under dir, relative to it.
func names(t *testing.T, dir string) map[string]bool {
	t.Helper()

	out := map[string]bool{}
	require.NoError(t, filepath.WalkDir(dir, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, p)
		out[rel] = true

		return err
	}))

	return out
}

// A new session holds every name a status, HEAD or PATCH opens from the start:
// uploading and starting a complete create none of them, they only remove
// pending markers and replace files in place. On NFS a name created later can
// stay hidden behind another client's cache of failed lookups.
func TestUploadSession_ReadPathsArePrecreated(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)

	s, err := CreateUploadSession(home, manifestOf(files, "m", "v1", false))
	require.NoError(t, err)
	assert.True(t, s.Manifest.Precreated)

	before := names(t, s.dir)

	for i, f := range s.Manifest.Files {
		assert.True(t, before[filepath.Join(uploadTreeDir, filepath.FromSlash(f.Path))], f.Path)
		assert.True(t, before[filepath.Join(uploadPendingDir, strconv.Itoa(i))], f.Path)
	}

	assert.True(t, before[uploadCompletionName])

	rec, err := s.Completion()
	require.NoError(t, err)
	assert.Nil(t, rec, "the placeholder reads as no complete yet")

	status, err := s.Status()
	require.NoError(t, err)

	for _, f := range status {
		assert.False(t, f.Created, f.Path)
		assert.False(t, f.Complete, "%s, even when empty", f.Path)
	}

	writeAll(t, s, files)

	_, err = s.BeginComplete("host/a", false)
	require.NoError(t, err)

	for name := range names(t, s.dir) {
		if filepath.Dir(name) == uploadStateDir {
			continue // hash state only costs a read-back when it is not seen
		}

		assert.True(t, before[name], "%s was created after the session", name)
	}

	status, err = s.Status()
	require.NoError(t, err)

	for _, f := range status {
		assert.True(t, f.Created && f.Complete, f.Path)
	}
}

func TestUploadSession_CreateFileOncePrecreated(t *testing.T) {
	home := t.TempDir()

	s, err := CreateUploadSession(home, UploadManifest{Name: "m", Version: "v1", Files: []UploadFile{
		{Path: "d/a.bin", Size: 1}, {Path: "empty", Size: 0},
	}})
	require.NoError(t, err)

	offset, created, err := s.FileOffset(1)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Zero(t, offset)

	require.NoError(t, s.CreateFile(1))
	assert.ErrorIs(t, s.CreateFile(1), ErrUploadFileExists)

	_, created, err = s.FileOffset(1)
	require.NoError(t, err)
	assert.True(t, created, "an empty file is complete once created")

	require.NoError(t, s.Delete())
	assert.ErrorIs(t, s.CreateFile(0), ErrUploadNotFound)
}

// toEarlierLayout turns s into a session as an earlier version created it: no
// placeholder record, no markers, and no file before it is created.
func toEarlierLayout(t *testing.T, s *UploadSession) *UploadSession {
	t.Helper()

	for _, f := range s.Manifest.Files {
		require.NoError(t, os.Remove(s.dataPath(f.Path)))
	}

	require.NoError(t, os.RemoveAll(filepath.Join(s.dir, uploadPendingDir)))
	require.NoError(t, os.Remove(s.completionPath()))

	s.Manifest.Precreated = false
	data, err := json.Marshal(s.Manifest)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "precreated")
	require.NoError(t, os.WriteFile(filepath.Join(s.dir, uploadManifestName), data, 0o644))

	opened, err := OpenUploadSession(s.home, s.Manifest.ID)
	require.NoError(t, err)

	return opened
}

func TestUploadSession_EarlierLayout(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)

	s, err := CreateUploadSession(home, manifestOf(files, "m", "v1", false))
	require.NoError(t, err)

	s = toEarlierLayout(t, s)
	require.False(t, s.Manifest.Precreated)

	rec, err := s.Completion()
	require.NoError(t, err)
	assert.Nil(t, rec)

	status, err := s.Status()
	require.NoError(t, err)

	for _, f := range status {
		assert.False(t, f.Created, f.Path)
	}

	require.NoError(t, s.CreateFile(0))
	assert.ErrorIs(t, s.CreateFile(0), ErrUploadFileExists)
	require.NoError(t, os.Remove(s.dataPath(s.Manifest.Files[0].Path)))

	writeAll(t, s, files)

	result, err := complete(s, false)
	require.NoError(t, err)
	assert.NotNil(t, result.Model)
	assert.DirExists(t, ModelDir(home, "m", "v1"))
}
