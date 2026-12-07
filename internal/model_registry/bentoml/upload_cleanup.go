package bentoml

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	"k8s.io/klog/v2"
)

// UploadIdleTimeout is how long an upload session may go without activity
// before cleanup removes it, finished or not.
const UploadIdleTimeout = 24 * time.Hour

// CleanupUploadSessions removes upload sessions idle for idleAfter (zero means
// UploadIdleTimeout). A session's activity is its v7 id's time or the newest
// mtime inside it, whichever is later: a PATCH moves its file's mtime and a
// running complete rewrites its record, so a long upload or complete is never
// taken for an abandoned one, however old the session is.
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

	var errs []string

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

		trash, err := moveToTrash(homePath, dir)
		if err == nil && trash != "" {
			err = os.RemoveAll(trash)
		}

		if err != nil {
			errs = append(errs, err.Error())

			continue
		}

		klog.Infof("removed upload session %s, idle for more than %s", id, idleAfter)
	}

	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}

	return nil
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
