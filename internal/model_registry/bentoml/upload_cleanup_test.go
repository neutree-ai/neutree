package bentoml

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// touchAll sets every mtime under dir.
func touchAll(t *testing.T, dir string, at time.Time) {
	t.Helper()

	require.NoError(t, filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		return os.Chtimes(p, at, at)
	}))
}

func TestCleanupUploadSessions(t *testing.T) {
	now := time.Now()

	cases := []struct {
		name    string
		created time.Duration // before now
		idle    time.Duration // the cleanup setting
		// touched, if set, is the file whose mtime is now.
		touched string
		removed bool
	}{
		{name: "young session", created: time.Hour, removed: false},
		{name: "old and idle", created: 30 * time.Hour, removed: true},
		{name: "old but a file is being written", created: 30 * time.Hour, touched: "tree/model.safetensors", removed: false},
		{name: "old but a complete is running", created: 30 * time.Hour, touched: uploadCompletionName, removed: false},
		{name: "shorter idle setting", created: 2 * time.Hour, idle: time.Hour, removed: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			files := uploadModel(t)

			s, err := CreateUploadSession(home, manifestOf(files, "m", "v1", false))
			require.NoError(t, err)
			writeAll(t, s, files)

			c, err := s.BeginComplete("host/a", false)
			require.NoError(t, err)
			c.Fail(UploadFailure{Reason: "test"})

			created := now.Add(-tc.created)
			dir := filepath.Join(home, stagingDirName, uploadPrefix+v7At(t, created))
			require.NoError(t, os.Rename(s.dir, dir))
			touchAll(t, dir, created)

			if tc.touched != "" {
				require.NoError(t, os.Chtimes(filepath.Join(dir, tc.touched), now, now))
			}

			// Entries that are not upload sessions are not this cleanup's.
			other := filepath.Join(home, stagingDirName, "unrelated")
			require.NoError(t, os.Mkdir(other, 0o755))
			touchAll(t, other, now.Add(-100*time.Hour))

			require.NoError(t, CleanupUploadSessions(home, now, tc.idle))

			if tc.removed {
				assert.NoDirExists(t, dir)
			} else {
				assert.DirExists(t, dir)
			}

			assert.DirExists(t, other)

			entries, err := os.ReadDir(filepath.Join(home, stagingDirName))
			require.NoError(t, err)
			assert.Len(t, entries, map[bool]int{true: 1, false: 2}[tc.removed], "no trash is left behind")
		})
	}
}

func TestCleanupUploadSessions_NoStaging(t *testing.T) {
	assert.NoError(t, CleanupUploadSessions(t.TempDir(), time.Now(), 0))
}

// stagingEntry makes .staging/<prefix><v7 id at created> with one file, every
// mtime at created.
func stagingEntry(t *testing.T, home, prefix string, created time.Time) string {
	t.Helper()

	dir := filepath.Join(home, stagingDirName, prefix+v7At(t, created))
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f"), []byte("x"), 0o600))
	touchAll(t, dir, created)

	return dir
}

func TestCleanupStore(t *testing.T) {
	now := time.Now()
	home := t.TempDir()

	staleImport := stagingEntry(t, home, stagingPrefix, now.Add(-StaleStagingAge-time.Hour))
	youngImport := stagingEntry(t, home, stagingPrefix, now.Add(-time.Hour))
	idleUpload := stagingEntry(t, home, uploadPrefix, now.Add(-UploadIdleTimeout-time.Hour))
	activeUpload := stagingEntry(t, home, uploadPrefix, now.Add(-UploadIdleTimeout-time.Hour))
	require.NoError(t, os.Chtimes(filepath.Join(activeUpload, "f"), now, now))

	require.NoError(t, CleanupStore(home, now, 0))

	assert.NoDirExists(t, staleImport, "publish residue is removed")
	assert.DirExists(t, youngImport)
	assert.NoDirExists(t, idleUpload, "idle sessions are removed")
	assert.DirExists(t, activeUpload)
}

// A residue failure does not stop session cleanup, and is still reported.
func TestCleanupStore_RunsBothPasses(t *testing.T) {
	now := time.Now()
	home := t.TempDir()

	require.NoError(t, os.MkdirAll(filepath.Join(home, InboxDirName), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, InboxDirName, inboxImporting), nil, 0o600))

	idleUpload := stagingEntry(t, home, uploadPrefix, now.Add(-UploadIdleTimeout-time.Hour))

	assert.Error(t, CleanupStore(home, now, 0))
	assert.NoDirExists(t, idleUpload)
}
