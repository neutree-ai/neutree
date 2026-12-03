package bentoml

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListInbox(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, EnsureInbox(home))

	inbox := filepath.Join(home, InboxDirName)
	writeHFSharded(t, filepath.Join(inbox, "good"), 2)
	writeFile(t, filepath.Join(inbox, "bad", configFileName), []byte("{"))
	writeHFSingle(t, filepath.Join(inbox, inboxIncoming, "copying"))
	writeHFSingle(t, filepath.Join(inbox, ".hidden"))
	writeFile(t, filepath.Join(inbox, "loose-file.gguf"), []byte("GGUF"))

	for i := range 9 {
		writeFile(t, filepath.Join(inbox, "gguf-"+string(rune('a'+i)), "m.gguf"), []byte("GGUF"))
	}

	entries, err := ListInbox(context.Background(), home)
	require.NoError(t, err)
	require.Len(t, entries, 11)

	assert.Equal(t, "bad", entries[0].Name)
	assert.False(t, entries[0].Ready)

	good := entries[len(entries)-1]
	assert.Equal(t, "good", good.Name)
	assert.True(t, good.Ready, "%+v", good.Problems)
	assert.True(t, good.Claimable)
	assert.Equal(t, FormatSafetensors, good.Format)
	assert.Equal(t, 5, good.FileCount)
	assert.Positive(t, good.SizeBytes)
}

func TestListInboxClaimable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}

	home := t.TempDir()
	dir := filepath.Join(home, InboxDirName, "ro")
	writeFile(t, filepath.Join(dir, "m.gguf"), []byte("GGUF"))
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	entries, err := ListInbox(context.Background(), home)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.True(t, entries[0].Ready)
	assert.False(t, entries[0].Claimable)
}

// A caller that gives up gets check_timeout for what is unfinished; a second
// caller joins the running round instead of starting another one.
func TestListInboxTimeoutJoinsRunningRound(t *testing.T) {
	home := t.TempDir()
	inbox := filepath.Join(home, InboxDirName)
	writeFile(t, filepath.Join(inbox, "a", "m.gguf"), []byte("GGUF"))

	// Stand in for a round stuck on NFS: listed, but its check never ends.
	round := &listRound{names: []string{"a"}, entries: map[string]InboxEntry{},
		listed: make(chan struct{}), finished: make(chan struct{})}
	close(round.listed)

	roundsMu.Lock()
	rounds[inbox] = round
	roundsMu.Unlock()

	t.Cleanup(func() {
		roundsMu.Lock()
		delete(rounds, inbox)
		roundsMu.Unlock()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	entries, err := ListInbox(ctx, home)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.False(t, entries[0].Ready)
	assert.Equal(t, ProblemCheckTimeout, entries[0].Problems[0].Code)
	assert.Equal(t, SeverityError, entries[0].Problems[0].Severity)
}

func TestListInboxWithoutInbox(t *testing.T) {
	entries, err := ListInbox(context.Background(), t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestImportInbox(t *testing.T) {
	home := t.TempDir()
	writeHFSharded(t, filepath.Join(home, InboxDirName, "qwen-dl"), 2)

	result, err := ImportInbox(context.Background(), home, "qwen-dl", "qwen3", "v1", false)
	require.NoError(t, err)
	assert.Equal(t, "v1", result.Model.Version)
	assert.Empty(t, result.Warnings)

	assert.NoDirExists(t, filepath.Join(home, InboxDirName, "qwen-dl"))

	detail, err := GetModelDetail(home, "qwen3", "latest")
	require.NoError(t, err)
	assert.Equal(t, "v1", detail.Version)

	listed, err := ListModels(home)
	require.NoError(t, err)
	require.Len(t, listed, 1)

	claims, err := os.ReadDir(filepath.Join(home, InboxDirName, inboxImporting))
	require.NoError(t, err)
	assert.Empty(t, claims)
}

func TestImportInboxWarningsDoNotBlock(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, InboxDirName, "bin")
	writeFile(t, filepath.Join(dir, "pytorch_model.bin"), []byte("pickle"))
	writeFile(t, filepath.Join(dir, "weights.bin.part"), []byte("x"))

	result, err := ImportInbox(context.Background(), home, "bin", "m", "v1", false)
	require.NoError(t, err)

	var codes []string
	for _, w := range result.Warnings {
		codes = append(codes, w.Code)
	}

	assert.ElementsMatch(t, []string{ProblemTempFiles, ProblemConfigMissing, ProblemTokenizerMissing}, codes)
}

func TestImportInboxRejections(t *testing.T) {
	home := t.TempDir()
	inbox := filepath.Join(home, InboxDirName)
	writeHFSingle(t, filepath.Join(inbox, "broken"))
	require.NoError(t, os.Truncate(filepath.Join(inbox, "broken", singleSafetensors), 30))
	writeHFSingle(t, filepath.Join(inbox, "fine"))

	_, err := ImportInbox(context.Background(), home, "broken", "m", "v1", false)

	var checkErr *CheckFailedError
	require.ErrorAs(t, err, &checkErr)
	assert.Equal(t, ProblemShardTruncated, checkErr.Problems[0].Code)
	assert.DirExists(t, filepath.Join(inbox, "broken"), "a rejected directory goes back where it was")

	_, err = ImportInbox(context.Background(), home, "missing", "m", "v1", false)
	require.ErrorIs(t, err, ErrInboxEntryNotFound)

	for _, dir := range []string{"..", ".incoming", "a/b", ""} {
		_, err = ImportInbox(context.Background(), home, dir, "m", "v1", false)
		require.ErrorIs(t, err, ErrInvalidArgument, dir)
	}

	for _, version := range []string{"../v1", "a:b"} {
		_, err = ImportInbox(context.Background(), home, "fine", "m", version, false)
		require.ErrorIs(t, err, ErrInvalidArgument, version)
	}
}

func TestImportInboxSameVersion(t *testing.T) {
	home := t.TempDir()
	inbox := filepath.Join(home, InboxDirName)
	writeHFSingle(t, filepath.Join(inbox, "a"))
	writeHFSingle(t, filepath.Join(inbox, "b"))
	writeFile(t, filepath.Join(inbox, "b", "marker"), []byte("b"))

	_, err := ImportInbox(context.Background(), home, "a", "m", "v1", false)
	require.NoError(t, err)

	_, err = ImportInbox(context.Background(), home, "b", "m", "v1", false)
	require.ErrorIs(t, err, ErrModelExists)
	assert.DirExists(t, filepath.Join(inbox, "b"))

	_, err = ImportInbox(context.Background(), home, "b", "m", "v1", true)
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(home, "models", "m", "v1", "marker"))
}

func TestImportInboxGivesBackToFailedWhenNameIsTaken(t *testing.T) {
	home := t.TempDir()
	inbox := filepath.Join(home, InboxDirName)
	writeHFSingle(t, filepath.Join(inbox, "x"))
	require.NoError(t, os.Truncate(filepath.Join(inbox, "x", singleSafetensors), 30))

	id, err := uuid.NewV7()
	require.NoError(t, err)

	claimed := filepath.Join(inbox, inboxImporting, "x-"+id.String())
	require.NoError(t, os.MkdirAll(filepath.Dir(claimed), 0o755))
	require.NoError(t, os.Rename(filepath.Join(inbox, "x"), claimed))

	// Someone dropped a new inbox/x while the claimed one was being checked.
	writeFile(t, filepath.Join(inbox, "x", "new"), []byte("new"))

	where := giveBack(inbox, claimed, filepath.Join(inbox, "x"))
	assert.Equal(t, filepath.Join(InboxDirName, inboxFailed, "x-"+id.String()), where)
	assert.FileExists(t, filepath.Join(inbox, "x", "new"))
}

func TestImportInboxConcurrentClaims(t *testing.T) {
	home := t.TempDir()
	writeHFSharded(t, filepath.Join(home, InboxDirName, "dir"), 4)

	const racers = 8

	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		errs  = make([]error, racers)
	)

	for i := range racers {
		wg.Add(1)

		go func() {
			defer wg.Done()
			<-start

			_, errs[i] = ImportInbox(context.Background(), home, "dir", "m", "v1", false)
		}()
	}

	close(start)
	wg.Wait()

	succeeded := 0

	for _, err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrImportInProgress), errors.Is(err, ErrModelExists), errors.Is(err, ErrInboxEntryNotFound):
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}

	assert.Equal(t, 1, succeeded)
}

func TestImportInboxInProgressWhileClaimed(t *testing.T) {
	home := t.TempDir()
	writeHFSingle(t, filepath.Join(home, InboxDirName, inboxImporting, "dir-3f1c3a2e-9d4b-4c55-8d1e-1a2b3c4d5e6f"))

	_, err := ImportInbox(context.Background(), home, "dir", "m", "v1", false)
	require.ErrorIs(t, err, ErrImportInProgress)

	// A name that merely shares a prefix is not a claim.
	_, err = ImportInbox(context.Background(), home, "di", "m", "v1", false)
	require.ErrorIs(t, err, ErrInboxEntryNotFound)
}

func v7At(t *testing.T, at time.Time) string {
	t.Helper()

	id, err := uuid.NewV7()
	require.NoError(t, err)

	// The first 48 bits are the Unix time in milliseconds.
	ms := uint64(at.UnixMilli())
	for i := 0; i < 6; i++ {
		id[i] = byte(ms >> (8 * (5 - i)))
	}

	return id.String()
}

func TestCleanupResidue(t *testing.T) {
	home := t.TempDir()
	inbox := filepath.Join(home, InboxDirName)
	importing := filepath.Join(inbox, inboxImporting)
	now := time.Now()

	stale := "qwen-" + v7At(t, now.Add(-11*time.Minute))
	fresh := "fresh-" + v7At(t, now.Add(-time.Minute))
	taken := "taken-" + v7At(t, now.Add(-time.Hour))

	writeHFSingle(t, filepath.Join(importing, stale))
	writeHFSingle(t, filepath.Join(importing, fresh))
	writeHFSingle(t, filepath.Join(importing, taken))
	writeFile(t, filepath.Join(inbox, "taken", "other"), []byte("x"))

	staging := filepath.Join(home, stagingDirName)
	oldStage := stagingPrefix + v7At(t, now.Add(-25*time.Hour))
	newStage := stagingPrefix + v7At(t, now.Add(-time.Hour))
	writeFile(t, filepath.Join(staging, oldStage, "x"), nil)
	writeFile(t, filepath.Join(staging, newStage, "x"), nil)

	// Pre-v7 names fall back to mtime.
	legacy := filepath.Join(staging, stagingPrefix+"123456")
	writeFile(t, filepath.Join(legacy, "x"), nil)
	require.NoError(t, os.Chtimes(legacy, now.Add(-48*time.Hour), now.Add(-48*time.Hour)))

	require.NoError(t, CleanupResidue(home, now))

	assert.DirExists(t, filepath.Join(inbox, "qwen"))
	assert.DirExists(t, filepath.Join(importing, fresh))
	assert.FileExists(t, filepath.Join(inbox, "taken", "other"))
	assert.DirExists(t, filepath.Join(inbox, inboxFailed, taken))

	assert.NoDirExists(t, filepath.Join(staging, oldStage))
	assert.DirExists(t, filepath.Join(staging, newStage))
	assert.NoDirExists(t, legacy)

	// A second cleaner, as on another replica, finds nothing left to do.
	require.NoError(t, CleanupResidue(home, now))
}

func TestCleanupResidueConcurrent(t *testing.T) {
	home := t.TempDir()
	now := time.Now()

	for i := range 20 {
		name := "m" + string(rune('a'+i)) + "-" + v7At(t, now.Add(-time.Hour))
		writeHFSingle(t, filepath.Join(home, InboxDirName, inboxImporting, name))
	}

	var wg sync.WaitGroup

	for range 4 {
		wg.Add(1)

		go func() {
			defer wg.Done()
			_ = CleanupResidue(home, now)
		}()
	}

	wg.Wait()

	entries, err := os.ReadDir(filepath.Join(home, InboxDirName))
	require.NoError(t, err)

	returned := 0

	for _, e := range entries {
		if e.Name()[0] != '.' {
			returned++
		}
	}

	assert.Equal(t, 20, returned)

	left, err := os.ReadDir(filepath.Join(home, InboxDirName, inboxImporting))
	require.NoError(t, err)
	assert.Empty(t, left)
}
