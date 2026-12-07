package bentoml

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUploadSession_BeginRecordsCompleting(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)

	s, err := CreateUploadSession(home, manifestOf(files, "m", "v1", false))
	require.NoError(t, err)

	rec, err := s.Completion()
	require.NoError(t, err)
	assert.Nil(t, rec, "no record before complete is asked for")

	writeAll(t, s, files)

	_, err = s.BeginComplete("host/a", true)
	require.NoError(t, err)

	rec, err = s.Completion()
	require.NoError(t, err)
	assert.Equal(t, UploadPhaseCompleting, rec.Phase)
	assert.Equal(t, CompleteStepChecking, rec.Step)
	assert.Equal(t, "host/a", rec.Owner)
	assert.True(t, rec.Force)
	assert.False(t, s.Published())
}

// Files whose streaming hash was lost are read back, several at once; each sum
// is kept, so a complete that fails later does not read them again.
func TestUploadSession_RehashIsKeptAcrossRetries(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)

	for _, name := range []string{"a.bin", "b.bin", "c.bin", "d.bin", "e.bin"} {
		files["extra/"+name] = safetensorsLike(1<<20, name[0])
	}

	s, err := CreateUploadSession(home, manifestOf(files, "m", "v1", false))
	require.NoError(t, err)
	writeAll(t, s, files)

	var total int64

	for i, f := range s.Manifest.Files {
		s.dropHashState(i)
		total += f.Size
	}

	c, err := s.BeginComplete("host/a", false)
	require.NoError(t, err)

	_, err = c.Run(context.Background(), func() error { return assert.AnError })
	require.ErrorIs(t, err, assert.AnError)
	c.Fail(UploadFailure{Reason: "test", Message: err.Error()})

	rec, err := s.Completion()
	require.NoError(t, err)
	assert.Equal(t, UploadPhaseFailed, rec.Phase)
	assert.Equal(t, total, rec.HashBytes)
	assert.Equal(t, total, rec.HashedBytes)

	for i, f := range s.Manifest.Files {
		assert.NotNil(t, s.loadHashState(i, f.Size), f.Path)
	}

	result, err := complete(s, false)
	require.NoError(t, err)
	assert.Empty(t, result.Rehashed, "the sums read back the first time are reused")

	for p, data := range files {
		assert.Equal(t, sha(data), readChecksum(t, ModelDir(home, "m", "v1"), p), p)
	}
}

func safetensorsLike(n int, seed byte) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i) * seed
	}

	return out
}

func TestUploadSession_RunStopsWhenCanceled(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)

	s, err := CreateUploadSession(home, manifestOf(files, "m", "v1", false))
	require.NoError(t, err)
	writeAll(t, s, files)

	c, err := s.BeginComplete("host/a", false)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = c.Run(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.NoDirExists(t, ModelDir(home, "m", "v1"))
}
