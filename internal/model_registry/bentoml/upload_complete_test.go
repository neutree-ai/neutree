package bentoml

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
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
	assert.False(t, s.treeGone())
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

// A latest pointer that fails to update after the rename leaves the model
// published, so the complete succeeds rather than being recorded as failed.
func TestUploadSession_LatestFailureStillPublishes(t *testing.T) {
	home := t.TempDir()
	files := uploadModel(t)

	s, err := CreateUploadSession(home, manifestOf(files, "m", "v1", false))
	require.NoError(t, err)
	writeAll(t, s, files)

	// A non-empty directory where latest goes cannot be renamed over.
	latest := filepath.Join(filepath.Dir(ModelDir(home, "m", "v1")), v1.LatestVersion)
	require.NoError(t, os.MkdirAll(filepath.Join(latest, "x"), 0o755))

	result, err := complete(s, false)
	require.NoError(t, err)
	require.NotNil(t, result.Model)
	assert.DirExists(t, ModelDir(home, "m", "v1"))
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

	sum, rehashed, err := s.fileSum(context.Background(), 0, s.usableSavedHash(0), nil)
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

			sum, rehashed, err := s.fileSum(context.Background(), 0, s.usableSavedHash(0), &done)
			require.NoError(t, err)
			assert.Equal(t, sha(data), sum)
			assert.Equal(t, tc.rehashed, rehashed)

			if tc.rehashed && !tc.resumed {
				assert.Equal(t, int64(len(data))-tc.savedAt, done.Load(), "only the gap is read back")
			}
		})
	}
}

// slowSync makes syncData block until the returned release is called, and
// counts the syncs started.
func slowSync(t *testing.T) (started *atomic.Int64, release func()) {
	t.Helper()

	orig := syncData
	gate := make(chan struct{})
	started = &atomic.Int64{}

	syncData = func(f *os.File) error {
		started.Add(1)
		<-gate

		return f.Sync()
	}

	var once sync.Once

	release = func() { once.Do(func() { close(gate) }) }

	t.Cleanup(func() {
		release()
		syncData = orig
	})

	return started, release
}

// A slow sync must not hold up the write: the data keeps flowing while a
// checkpoint waits for the store, and no checkpoint is saved before its sync.
func TestUploadSession_CheckpointDoesNotBlockWrite(t *testing.T) {
	smallCheckpoints(t)

	started, release := slowSync(t)

	data := safetensorsLike(12<<20+777, 9)
	s := oneFileSession(t, data)

	done := make(chan error, 1)

	go func() {
		_, err := s.WriteAt(0, 0, bytes.NewReader(data))
		done <- err
	}()

	// Far more than the pipeline's buffers past the first checkpoint, all while
	// its sync is stuck.
	require.Eventually(t, func() bool {
		size, _, err := s.FileOffset(0)

		return err == nil && size == int64(len(data))
	}, 5*time.Second, 10*time.Millisecond, "the write stalls behind the sync")

	require.Eventually(t, func() bool { return started.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int64(1), started.Load(), "later checkpoints wait instead of starting syncs")

	h, _ := s.savedHash(0)
	assert.Nil(t, h, "no hash is saved before its sync returns")

	release()
	require.NoError(t, <-done)

	assert.LessOrEqual(t, started.Load(), int64(2), "checkpoints offered during the sync were merged")

	sum, rehashed, err := s.fileSum(context.Background(), 0, s.usableSavedHash(0), nil)
	require.NoError(t, err)
	assert.False(t, rehashed)
	assert.Equal(t, sha(data), sum)
}

// A checkpoint saved behind the write resumes to the right hash after a
// restart, here simulated by cutting the write off mid-stream.
func TestUploadSession_BackgroundCheckpointResumes(t *testing.T) {
	smallCheckpoints(t)

	data := safetensorsLike(9<<20+31, 4)
	s := oneFileSession(t, data)

	pr, pw := io.Pipe()
	done := make(chan error, 1)

	go func() {
		_, err := s.WriteAt(0, 0, pr)
		done <- err
	}()

	cut := 6<<20 + 5
	_, err := pw.Write(data[:cut])
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		_, at := s.savedHash(0)

		return at >= 4<<20
	}, 5*time.Second, 10*time.Millisecond)

	// The request breaks: the last checkpoint stands.
	pw.CloseWithError(errors.New("client went away"))
	require.Error(t, <-done)

	h, at := s.savedHash(0)
	require.NotNil(t, h)
	assert.Equal(t, sha(data[:at]), hex.EncodeToString(h.Sum(nil)))

	size, _, err := s.FileOffset(0)
	require.NoError(t, err)
	require.GreaterOrEqual(t, size, at)

	_, err = s.WriteAt(0, size, bytes.NewReader(data[size:]))
	require.NoError(t, err)

	sum, rehashed, err := s.fileSum(context.Background(), 0, s.usableSavedHash(0), nil)
	require.NoError(t, err)
	assert.False(t, rehashed, "the resumed write caught the hash up")
	assert.Equal(t, sha(data), sum)
}

// While a save runs, newer checkpoints replace the waiting one: only the
// latest is saved, in order, and close saves it.
func TestHashSaver_KeepsOnlyLatest(t *testing.T) {
	gate := make(chan struct{})
	syncing := make(chan struct{}, 10)

	var saved []int64

	c := newHashSaver(func() error {
		syncing <- struct{}{}
		<-gate

		return nil
	}, func(st hashState) error {
		saved = append(saved, st.Offset)

		return nil
	}, func(error) {})

	c.offer(hashState{Offset: 1})
	<-syncing

	for i := int64(2); i <= 5; i++ {
		c.offer(hashState{Offset: i}) // never blocks
	}

	close(gate)
	c.close()

	assert.Equal(t, []int64{1, 5}, saved)
}

// A failed sync saves nothing.
func TestHashSaver_FailedSyncSavesNothing(t *testing.T) {
	var saved, failed int

	c := newHashSaver(func() error { return errors.New("io") }, func(hashState) error {
		saved++

		return nil
	}, func(error) { failed++ })

	c.offer(hashState{Offset: 1})
	c.close()

	assert.Zero(t, saved)
	assert.Equal(t, 1, failed)
}
