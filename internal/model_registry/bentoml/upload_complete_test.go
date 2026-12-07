package bentoml

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"sync/atomic"
	"testing"
	"time"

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
		_, at := s.savedHash(i)
		assert.Equal(t, f.Size, at, f.Path)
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

func smallCheckpoints(t *testing.T) {
	t.Helper()

	orig := hashCheckpointBytes
	hashCheckpointBytes = 1 << 20

	t.Cleanup(func() { hashCheckpointBytes = orig })
}

func oneFileSession(t *testing.T, data []byte) *UploadSession {
	t.Helper()

	s, err := CreateUploadSession(t.TempDir(), UploadManifest{
		Name: "m", Version: "v1", Files: []UploadFile{{Path: "w.bin", Size: int64(len(data))}},
	})
	require.NoError(t, err)
	require.NoError(t, s.CreateFile(0))

	return s
}

// A write that is still running has its hash saved every checkpoint, so a
// restart now would leave at most a checkpoint to read back.
func TestUploadSession_HashCheckpoints(t *testing.T) {
	smallCheckpoints(t)

	data := safetensorsLike(5<<20+12345, 3)
	s := oneFileSession(t, data)

	pr, pw := io.Pipe()
	done := make(chan error, 1)

	go func() {
		_, err := s.WriteAt(0, 0, pr)
		done <- err
	}()

	_, err := pw.Write(data[:5<<20+100])
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, at := s.savedHash(0)

		return at >= 4<<20
	}, 5*time.Second, 10*time.Millisecond)

	h, at := s.savedHash(0)
	assert.Equal(t, sha(data[:at]), hex.EncodeToString(h.Sum(nil)), "the checkpoint is the hash of the prefix it names")

	size, _, err := s.FileOffset(0)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, size, at, "no checkpoint is ahead of the data")

	_, err = pw.Write(data[5<<20+100:])
	require.NoError(t, err)
	require.NoError(t, pw.Close())
	require.NoError(t, <-done)

	sum, rehashed, err := s.fileSum(context.Background(), 0, int64(len(data)), nil)
	require.NoError(t, err)
	assert.False(t, rehashed)
	assert.Equal(t, sha(data), sum)
}

// A hash saved short of where the data ends, as a restart between checkpoints
// leaves it, is caught up from the file: by the next write, or by Complete.
func TestUploadSession_HashCatchesUp(t *testing.T) {
	smallCheckpoints(t)

	data := safetensorsLike(8<<20, 5)
	cut := int64(6 << 20)

	cases := []struct {
		name     string
		savedAt  int64
		resumed  bool // a write continues from cut
		rehashed bool
	}{
		{name: "next write reads the gap back", savedAt: 2 << 20, resumed: true},
		{name: "complete reads the rest back", savedAt: 2 << 20, rehashed: true},
		{name: "gap too large for a write is left to complete", savedAt: 1 << 20 / 2, resumed: true, rehashed: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := oneFileSession(t, data)

			end := cut
			if !tc.resumed {
				end = int64(len(data))
			}

			_, err := s.WriteAt(0, 0, bytes.NewReader(data[:end]))
			require.NoError(t, err)

			// As if the server died after this checkpoint, with data written past it.
			prefix := sha256.New()
			prefix.Write(data[:tc.savedAt])
			require.NoError(t, s.saveHashState(0, tc.savedAt, prefix))

			if tc.resumed {
				_, err = s.WriteAt(0, cut, bytes.NewReader(data[cut:]))
				require.NoError(t, err)
			}

			var done atomic.Int64

			sum, rehashed, err := s.fileSum(context.Background(), 0, int64(len(data)), &done)
			require.NoError(t, err)
			assert.Equal(t, sha(data), sum)
			assert.Equal(t, tc.rehashed, rehashed)

			if tc.rehashed && !tc.resumed {
				assert.Equal(t, int64(len(data))-tc.savedAt, done.Load(), "only the gap is read back")
			}
		})
	}
}
