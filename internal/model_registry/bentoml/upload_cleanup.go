package bentoml

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"k8s.io/klog/v2"
)

// UploadIdleTimeout is how long an upload session may go without activity
// before cleanup removes it, finished or not.
const UploadIdleTimeout = 24 * time.Hour

// CleanupStore is the one maintenance pass for a store this process writes:
// publish residue (CleanupResidue) and idle upload sessions
// (CleanupUploadSessions). It runs both even when one fails.
func CleanupStore(homePath string, now time.Time, idleAfter time.Duration) error {
	residueErr := CleanupResidue(homePath, now)

	return errors.Join(residueErr, CleanupUploadSessions(homePath, now, idleAfter))
}

// CleanupUploadSessions removes upload sessions idle for idleAfter (zero means
// UploadIdleTimeout). Activity is the newest of the v7 id's time and every
// mtime inside the session, so a long upload or complete is never taken for
// an abandoned one.
func CleanupUploadSessions(homePath string, now time.Time, idleAfter time.Duration) error {
	if idleAfter <= 0 {
		idleAfter = UploadIdleTimeout
	}

	staging := filepath.Join(homePath, stagingDirName)

	entries, err := os.ReadDir(staging)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		return err
	}

	var errs []error

	for _, d := range entries {
		id, err := uuid.Parse(strings.TrimPrefix(d.Name(), uploadPrefix))
		if !strings.HasPrefix(d.Name(), uploadPrefix) || err != nil {
			continue
		}

		created, ok := createdAt(id)
		if !ok || now.Sub(created) < idleAfter {
			continue
		}

		dir := filepath.Join(staging, d.Name())
		if active := activeSince(dir, now.Add(-idleAfter)); active {
			continue
		}

		if _, err := discard(homePath, dir); err != nil {
			errs = append(errs, err)

			continue
		}

		klog.Infof("removed upload session %s, idle for more than %s", id, idleAfter)
	}

	return errors.Join(errs...)
}

// activeSince reports whether anything in dir was modified after since. An
// entry that cannot be read counts as active: removing a session is not undone.
func activeSince(dir string, since time.Time) bool {
	active := false

	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			active = true

			return filepath.SkipAll
		}

		info, err := d.Info()
		if err != nil || info.ModTime().After(since) {
			active = true

			return filepath.SkipAll
		}

		return nil
	})

	return active
}
