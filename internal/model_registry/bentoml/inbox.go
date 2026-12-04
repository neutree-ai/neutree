package bentoml

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	"k8s.io/klog/v2"
)

// Inbox layout under the registry root. Users copy into inbox/.incoming/<dir>
// and mv it to inbox/<dir> when the copy is complete; dot entries are never
// listed or importable.
const (
	InboxDirName   = "inbox"
	inboxIncoming  = ".incoming"
	inboxImporting = ".importing"
	inboxFailed    = ".failed"
	claimSuffixLen = 1 + 36 // "-" + uuid

	// ListTimeout bounds a whole listing; ListConcurrency bounds how many
	// directories are checked at once.
	ListTimeout     = 30 * time.Second
	ListConcurrency = 4

	// An inbox import is a rename plus header reads, so a claim this old was
	// left by a crashed server. A tar upload streams the whole model and may
	// legitimately run for hours.
	StaleClaimAge   = 10 * time.Minute
	StaleStagingAge = 24 * time.Hour
	// A forced publish holds a backup only between two renames, so one this old
	// was left by a crashed server.
	StaleBackupAge = 10 * time.Minute
)

var (
	ErrInboxEntryNotFound = errors.New("inbox directory not found")
	// ErrImportInProgress is returned to the loser of a claim race, and while an
	// earlier import of the same directory is still running.
	ErrImportInProgress = errors.New("this directory is already being imported")
)

// CheckFailedError carries the problems that stopped an import.
type CheckFailedError struct {
	Problems []Problem
}

func (e *CheckFailedError) Error() string {
	errs := withSeverity(e.Problems, SeverityError)
	msgs := make([]string, 0, len(errs))

	for _, p := range errs {
		msgs = append(msgs, p.Message)
	}

	return "model directory failed the structure check: " + strings.Join(msgs, "; ")
}

type InboxEntry struct {
	Name      string      `json:"name"`
	SizeBytes int64       `json:"size_bytes"`
	FileCount int         `json:"file_count"`
	Format    ModelFormat `json:"format"`
	// Ready means the shallow check found no error; a deep check at import time
	// can still fail (truncated shards).
	Ready bool `json:"ready"`
	// Claimable means the server may write the directory, which moving it to
	// another parent requires. Under root_squash a user's directory is not.
	Claimable bool      `json:"claimable"`
	Problems  []Problem `json:"problems"`
}

// EnsureInbox creates inbox/ and inbox/.incoming/.
func EnsureInbox(homePath string) error {
	return os.MkdirAll(filepath.Join(homePath, InboxDirName, inboxIncoming), 0o755)
}

// ValidateInboxDirName accepts a single directory name directly under inbox/.
func ValidateInboxDirName(dir string) error {
	if dir == "" || strings.ContainsAny(dir, `/\`+"\x00") || strings.HasPrefix(dir, ".") {
		return errors.Wrapf(ErrInvalidArgument, "%q is not an inbox directory name", dir)
	}

	return nil
}

// listRound is one listing of one inbox. Checks that hang on NFS cannot be
// cancelled, so a round is never abandoned and restarted: later callers join
// the running round instead of piling more stuck goroutines on top of it.
type listRound struct {
	mu       sync.Mutex
	names    []string
	entries  map[string]InboxEntry
	err      error
	listed   chan struct{}
	finished chan struct{}
}

var (
	roundsMu sync.Mutex
	rounds   = map[string]*listRound{}
)

// ListInbox checks every visible directory in inbox/ (shallow). Entries not
// checked when ctx expires come back with check_timeout instead of failing the
// listing.
func ListInbox(ctx context.Context, homePath string) ([]InboxEntry, error) {
	inbox := filepath.Join(homePath, InboxDirName)

	roundsMu.Lock()

	round, running := rounds[inbox]
	if !running {
		round = &listRound{entries: map[string]InboxEntry{}, listed: make(chan struct{}), finished: make(chan struct{})}
		rounds[inbox] = round

		go round.run(inbox, func() {
			roundsMu.Lock()
			delete(rounds, inbox)
			roundsMu.Unlock()
		})
	}

	roundsMu.Unlock()

	select {
	case <-round.listed:
	case <-ctx.Done():
		return nil, errors.Wrapf(ctx.Err(), "list %s", inbox)
	}

	if round.err != nil {
		return nil, round.err
	}

	select {
	case <-round.finished:
	case <-ctx.Done():
	}

	return round.snapshot(), nil
}

func (r *listRound) run(inbox string, done func()) {
	defer done()
	defer close(r.finished)

	r.names, r.err = readInboxNames(inbox)
	close(r.listed)

	if r.err != nil {
		return
	}

	sem := make(chan struct{}, ListConcurrency)

	var wg sync.WaitGroup

	for _, name := range r.names {
		wg.Add(1)

		sem <- struct{}{}

		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			entry := inboxEntry(filepath.Join(inbox, name), name)

			r.mu.Lock()
			r.entries[name] = entry
			r.mu.Unlock()
		}()
	}

	wg.Wait()
}

func (r *listRound) snapshot() []InboxEntry {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]InboxEntry, 0, len(r.names))

	for _, name := range r.names {
		entry, ok := r.entries[name]
		if !ok {
			entry = InboxEntry{Name: name, Format: FormatUnknown, Problems: []Problem{{
				Severity: SeverityError, Code: ProblemCheckTimeout,
				Message: "the check did not finish in time; refresh to retry. This says nothing about the model",
			}}}
		}

		out = append(out, entry)
	}

	return out
}

func readInboxNames(inbox string) ([]string, error) {
	dirents, err := os.ReadDir(inbox)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}

		return nil, err
	}

	names := []string{}

	for _, d := range dirents {
		if strings.HasPrefix(d.Name(), ".") || !d.IsDir() {
			continue
		}

		names = append(names, d.Name())
	}

	sort.Strings(names)

	return names, nil
}

func inboxEntry(path, name string) InboxEntry {
	entry := InboxEntry{Name: name, Format: FormatUnknown, Problems: []Problem{}}
	entry.Claimable = writable(path)

	report, err := CheckModelDir(context.Background(), path, CheckOptions{})
	if err != nil {
		entry.Problems = append(entry.Problems, Problem{Severity: SeverityError, Code: ProblemUnreadable, Message: err.Error()})

		return entry
	}

	entry.SizeBytes, entry.FileCount, entry.Format = report.SizeBytes, report.FileCount, report.Format
	entry.Ready = report.Ready()

	if report.Problems != nil {
		entry.Problems = report.Problems
	}

	return entry
}

type InboxImportResult struct {
	Model    *ModelYAML
	Warnings []Problem
}

// ImportInbox claims inbox/<dir> by renaming it into inbox/.importing/, checks
// it, and publishes it as name:version. The rename is the only concurrency
// guard, so it holds across api-server replicas. On failure the directory goes
// back to inbox/<dir>, or to inbox/.failed/ when that name was taken meanwhile.
func ImportInbox(ctx context.Context, homePath, dir, name, version string, force bool) (*InboxImportResult, error) {
	if err := ValidateInboxDirName(dir); err != nil {
		return nil, err
	}

	lname, lversion, err := ValidateNameVersion(name, version)
	if err != nil {
		return nil, err
	}

	inbox := filepath.Join(homePath, InboxDirName)
	src := filepath.Join(inbox, dir)

	info, err := os.Lstat(src)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}

		if claimedBySomeone(inbox, dir) {
			return nil, errors.Wrapf(ErrImportInProgress, "inbox/%s", dir)
		}

		return nil, errors.Wrapf(ErrInboxEntryNotFound, "inbox/%s", dir)
	}

	if !info.IsDir() {
		return nil, errors.Wrapf(ErrInboxEntryNotFound, "inbox/%s is not a directory", dir)
	}

	if !force && exists(filepath.Join(homePath, "models", lname, lversion)) {
		return nil, errors.Wrapf(ErrModelExists, "model %s:%s", lname, lversion)
	}

	if err := os.MkdirAll(filepath.Join(inbox, inboxImporting), 0o755); err != nil {
		return nil, errors.Wrap(err, "create inbox/.importing")
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}

	claimed := filepath.Join(inbox, inboxImporting, dir+"-"+id.String())
	if err := os.Rename(src, claimed); err != nil {
		if os.IsNotExist(err) {
			return nil, errors.Wrapf(ErrImportInProgress, "inbox/%s", dir)
		}

		return nil, errors.Wrapf(err, "claim inbox/%s", dir)
	}

	result, err := importClaimed(ctx, homePath, claimed, name, version, force)
	if err != nil {
		if where := giveBack(inbox, claimed, src); where != "" {
			err = errors.Wrapf(err, "directory was moved to %s", where)
		}

		return nil, err
	}

	return result, nil
}

func importClaimed(ctx context.Context, homePath, claimed, name, version string, force bool) (*InboxImportResult, error) {
	report, err := CheckModelDir(ctx, claimed, CheckOptions{Deep: true})
	if err != nil {
		return nil, err
	}

	if !report.Ready() {
		return nil, &CheckFailedError{Problems: report.Problems}
	}

	meta, err := publishModel(homePath, claimed, name, version, report.SizeBytes, force)
	if err != nil {
		return nil, err
	}

	return &InboxImportResult{Model: meta, Warnings: report.Warnings()}, nil
}

// giveBack undoes a claim and returns a non-empty path only when the directory
// could not go back to where the user left it.
func giveBack(inbox, claimed, src string) string {
	if _, err := os.Lstat(claimed); os.IsNotExist(err) {
		return ""
	}

	err := os.Rename(claimed, src)
	if err == nil {
		return ""
	}

	klog.Warningf("failed to return %s to %s: %v", claimed, src, err)

	failed := filepath.Join(inbox, inboxFailed, filepath.Base(claimed))
	if mkErr := os.MkdirAll(filepath.Dir(failed), 0o755); mkErr == nil {
		if mvErr := os.Rename(claimed, failed); mvErr == nil {
			return filepath.Join(InboxDirName, inboxFailed, filepath.Base(claimed))
		}
	}

	return filepath.Join(InboxDirName, inboxImporting, filepath.Base(claimed))
}

// splitClaim parses "<dir>-<uuid>" into the directory name and the claim id.
func splitClaim(name string) (string, uuid.UUID, bool) {
	if len(name) <= claimSuffixLen || name[len(name)-claimSuffixLen] != '-' {
		return "", uuid.UUID{}, false
	}

	id, err := uuid.Parse(name[len(name)-claimSuffixLen+1:])
	if err != nil {
		return "", uuid.UUID{}, false
	}

	return name[:len(name)-claimSuffixLen], id, true
}

func claimedBySomeone(inbox, dir string) bool {
	dirents, err := os.ReadDir(filepath.Join(inbox, inboxImporting))
	if err != nil {
		return false
	}

	for _, d := range dirents {
		if owner, _, ok := splitClaim(d.Name()); ok && owner == dir {
			return true
		}
	}

	return false
}

// createdAt reads the creation time a v7 UUID carries; false for other ids.
func createdAt(id uuid.UUID) (time.Time, bool) {
	if id.Version() != 7 {
		return time.Time{}, false
	}

	sec, nsec := id.Time().UnixTime()

	return time.Unix(sec, nsec), true
}

// CleanupResidue undoes what a crashed import left behind: claims older than
// StaleClaimAge go back to inbox/ (or .failed/), backups of replaced versions
// older than StaleBackupAge go back to models/ when nothing took their place
// and are deleted otherwise, and staging entries older than StaleStagingAge
// are deleted. Ages come from the v7 ids in the names, not from
// mtimes, which a claim or a slow copy does not move. Every step is a rename or
// a delete that a concurrent cleaner can only lose, so two replicas are safe.
func CleanupResidue(homePath string, now time.Time) error {
	var errs []string

	inbox := filepath.Join(homePath, InboxDirName)

	claims, err := os.ReadDir(filepath.Join(inbox, inboxImporting))
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, err.Error())
	}

	for _, d := range claims {
		dir, id, ok := splitClaim(d.Name())
		if !ok {
			continue
		}

		if at, ok := createdAt(id); !ok || now.Sub(at) < StaleClaimAge {
			continue
		}

		claimed := filepath.Join(inbox, inboxImporting, d.Name())
		if where := giveBack(inbox, claimed, filepath.Join(inbox, dir)); where != "" {
			klog.Warningf("stale inbox claim %s could not return to inbox/%s, now at %s", d.Name(), dir, where)
		} else {
			klog.Infof("returned stale inbox claim %s to inbox/%s", d.Name(), dir)
		}
	}

	staged, err := os.ReadDir(filepath.Join(homePath, stagingDirName))
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, err.Error())
	}

	for _, d := range staged {
		if strings.HasPrefix(d.Name(), replacedPrefix) {
			if stagingIsStale(homePath, d, replacedPrefix, StaleBackupAge, now) {
				if err := settleBackup(homePath, filepath.Join(homePath, stagingDirName, d.Name())); err != nil {
					errs = append(errs, err.Error())
				}
			}

			continue
		}

		if !strings.HasPrefix(d.Name(), stagingPrefix) || !stagingIsStale(homePath, d, stagingPrefix, StaleStagingAge, now) {
			continue
		}

		path := filepath.Join(homePath, stagingDirName, d.Name())
		if err := os.RemoveAll(path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err.Error())

			continue
		}

		klog.Infof("removed stale staging entry %s", path)
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}

	return nil
}

// stagingIsStale prefers the v7 id; entries named before ids carried a time
// fall back to their mtime.
func stagingIsStale(homePath string, d fs.DirEntry, prefix string, age time.Duration, now time.Time) bool {
	if id, err := uuid.Parse(strings.TrimPrefix(d.Name(), prefix)); err == nil {
		if at, ok := createdAt(id); ok {
			return now.Sub(at) >= age
		}
	}

	info, err := os.Lstat(filepath.Join(homePath, stagingDirName, d.Name()))

	return err == nil && now.Sub(info.ModTime()) >= age
}

// settleBackup handles one replaced-<id>/<name>/<version> entry. The backup is
// the only copy when the publish died before its new version arrived, so it is
// put back if models/<name>/<version> is still free and deleted only when the
// slot is taken. An entry whose layout is not understood is left alone.
func settleBackup(homePath, root string) error {
	names, err := os.ReadDir(root)
	if err != nil {
		return err
	}

	for _, n := range names {
		versions, err := os.ReadDir(filepath.Join(root, n.Name()))
		if err != nil {
			return err
		}

		for _, v := range versions {
			if err := restoreBackup(homePath, filepath.Join(root, n.Name(), v.Name()), n.Name(), v.Name()); err != nil {
				return err
			}
		}
	}

	if err := os.RemoveAll(root); err != nil && !os.IsNotExist(err) {
		return err
	}

	return nil
}

func restoreBackup(homePath, dir, name, version string) error {
	lname, lversion, err := ValidateNameVersion(name, version)
	if err != nil || lname != name || lversion != version {
		return errors.Errorf("unexpected backup layout at %s", dir)
	}

	target := ModelDir(homePath, name, version)
	if exists(target) {
		return nil
	}

	modelDir := filepath.Dir(target)
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		return err
	}

	if err := os.Rename(dir, target); err != nil {
		if os.IsExist(err) {
			return nil
		}

		return errors.Wrapf(err, "restore %s to %s", dir, target)
	}

	if latest, err := readLatest(modelDir); err == nil && latest == "" {
		if err := writeLatest(modelDir, version); err != nil {
			klog.Warningf("restored %s but could not set latest: %v", target, err)
		}
	}

	MarkStoreChanged(homePath)
	klog.Infof("restored replaced model %s:%s from %s", name, version, dir)

	return nil
}

// IsPermission reports a failure the store's ownership or export options
// cause, such as root_squash, as opposed to anything about the model.
func IsPermission(err error) bool {
	return errors.Is(err, fs.ErrPermission)
}
