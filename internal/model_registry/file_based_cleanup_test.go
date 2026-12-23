package model_registry

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
)

// oldStagingEntries makes a stale import entry (publish residue) and an idle
// upload session under home/.staging, both two days old.
func oldStagingEntries(t *testing.T, home string, now time.Time) (residue, session string) {
	t.Helper()

	at := now.Add(-48 * time.Hour)

	id, err := uuid.NewV7()
	require.NoError(t, err)

	// The first 48 bits of a v7 id are the Unix time in milliseconds.
	ms := uint64(at.UnixMilli())

	entry := func(prefix string) string {
		for i := 0; i < 6; i++ {
			id[i] = byte(ms >> (8 * (5 - i)))
		}

		id[15]++

		dir := filepath.Join(home, ".staging", prefix+id.String())
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.Chtimes(dir, at, at))

		return dir
	}

	return entry("import-"), entry("upload-")
}

func TestLocalCleanupUploadsCoversResidueAndSessions(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	residue, session := oldStagingEntries(t, home, now)

	store := &localFile{bentomlStore: bentomlStore{path: home}}
	require.NoError(t, store.CleanupUploads(now))

	assert.NoDirExists(t, residue)
	assert.NoDirExists(t, session)
}

func TestNFSCleanupUploadsCoversResidueAndSessions(t *testing.T) {
	now := time.Now()
	registry, _ := newTestNFSRegistry(t)
	require.NoError(t, bentoml.EnsureInbox(registry.path))
	residue, session := oldStagingEntries(t, registry.path, now)

	require.NoError(t, registry.CleanupUploads(now))

	assert.NoDirExists(t, residue)
	assert.NoDirExists(t, session)
}

// A vanished mount is reported, and nothing under the mount point is touched.
func TestNFSCleanupUploadsChecksTheMountFirst(t *testing.T) {
	now := time.Now()
	registry, mounter := newTestNFSRegistry(t)
	residue, session := oldStagingEntries(t, registry.path, now)

	mounter.MountPoints = nil

	require.ErrorIs(t, registry.CleanupUploads(now), ErrStorageUnavailable)
	assert.DirExists(t, residue)
	assert.DirExists(t, session)
}
