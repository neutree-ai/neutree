package bentoml

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

var (
	// ErrModelExists is returned when the target name:version is already in the
	// store. Publishing never overwrites.
	ErrModelExists = errors.New("model version already exists")
	// ErrInvalidArgument marks input that can never succeed as given.
	ErrInvalidArgument = errors.New("invalid argument")
)

// stagingDirName holds extractions in progress. It sits beside models/, not in
// it, so ListModels never walks into a half-written version.
const (
	stagingDirName = ".staging"
	stagingPrefix  = "import-"
	// replacedPrefix holds the version a forced publish replaces, laid out as
	// replaced-<uuidv7>/<name>/<version> so cleanup knows where it came from.
	replacedPrefix = "replaced-"

	// hfCacheDirName is the metadata directory `hf download --local-dir` leaves.
	hfCacheDirName = ".cache"
)

// ValidateNameVersion applies the rules every import path shares and returns
// the lowercased pair the store is laid out by.
func ValidateNameVersion(name, version string) (string, string, error) {
	lname, lversion := strings.ToLower(name), strings.ToLower(version)

	if err := v1.ValidateModelName(lname); err != nil {
		return "", "", errors.Wrap(ErrInvalidArgument, err.Error())
	}

	if err := v1.ValidateModelVersion(lversion); err != nil {
		return "", "", errors.Wrap(ErrInvalidArgument, err.Error())
	}

	return lname, lversion, nil
}

// PublishModel moves srcDir, a directory already on the store's filesystem,
// to models/<name>/<version> and points latest at it. srcDir is consumed on
// success and left in place (model.yaml restored) on failure. It does not run
// CheckModelDir; callers that take arbitrary directories do that first.
//
// An existing version is refused unless force is set. With force the old
// version is moved aside first and only deleted once the new one is in place,
// so a failure leaves it intact. Whether the version may be replaced (nothing
// serves it) is the caller's decision.
func PublishModel(homePath, srcDir, name, version string, force bool) (*ModelYAML, error) {
	return publishModel(homePath, srcDir, name, version, unknownSize, force)
}

// unknownSize makes publishModel measure srcDir itself.
const unknownSize = -1

// publishModel takes the size of srcDir (without .cache) when the caller has
// already measured it, so the tree is not walked a second time.
func publishModel(homePath, srcDir, name, version string, size int64, force bool) (*ModelYAML, error) {
	lname, lversion, err := ValidateNameVersion(name, version)
	if err != nil {
		return nil, err
	}

	finalDir := ModelDir(homePath, lname, lversion)
	modelDir := filepath.Dir(finalDir)

	if !force && exists(finalDir) {
		return nil, errors.Wrapf(ErrModelExists, "model %s:%s", lname, lversion)
	}

	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		return nil, errors.Wrap(err, "create model directory")
	}

	// Download metadata from `hf download --local-dir`; CLI packing skips it too.
	if err := os.RemoveAll(filepath.Join(srcDir, hfCacheDirName)); err != nil {
		return nil, errors.Wrap(err, "remove .cache")
	}

	meta, restore, err := writePublishedModelYAML(srcDir, name, version, size)
	if err == nil {
		err = ensureReadable(srcDir)
	}

	var aside backup
	if err == nil && force {
		aside, err = moveAside(homePath, finalDir)
	}

	// A published version always holds model.yaml, so rename onto it fails
	// (EEXIST/ENOTEMPTY) instead of replacing it. That makes the rename itself
	// the no-overwrite guard for concurrent publishers, on NFS as well.
	if err == nil {
		err = os.Rename(srcDir, finalDir)
		if os.IsExist(err) {
			err = errors.Wrapf(ErrModelExists, "model %s:%s", lname, lversion)
		}
	}

	if err != nil {
		restore()

		if aside.dir != "" {
			if backErr := os.Rename(aside.dir, finalDir); backErr != nil {
				klog.Errorf("failed to put model %s:%s back from %s: %v", lname, lversion, aside.dir, backErr)
			} else {
				_ = os.RemoveAll(aside.root)
			}
		}

		return nil, errors.Wrapf(err, "publish model %s:%s", lname, lversion)
	}

	if aside.root != "" {
		if rmErr := os.RemoveAll(aside.root); rmErr != nil {
			// .staging cleanup in the registry controller collects it later.
			klog.Warningf("failed to remove replaced model %s:%s at %s: %v", lname, lversion, aside.root, rmErr)
		}
	}

	MarkStoreChanged(homePath)

	if !shouldMoveLatest(modelDir, lversion, aside.dir != "") {
		return meta, nil
	}

	if err := writeLatest(modelDir, lversion); err != nil {
		return meta, errors.Wrapf(err, "model %s:%s is published but latest was not updated", lname, lversion)
	}

	return meta, nil
}

// shouldMoveLatest keeps latest where it is when a force replaces some other,
// older version: replacing v1 must not turn latest back from v2 to v1. A new
// version, or a missing or unreadable pointer, moves it as before.
func shouldMoveLatest(modelDir, version string, replaced bool) bool {
	if !replaced {
		return true
	}

	pointed, err := readLatest(modelDir)
	if err != nil {
		return true
	}

	return pointed == "" || pointed == version
}

// ensureReadable makes sure readers that are neither the owner nor the group,
// such as a squashed client mounting the export, can traverse srcDir. A
// directory that already allows it is left alone: under root_squash the server
// may write an operator's directory through its group or ACL but not chmod it.
func ensureReadable(srcDir string) error {
	info, err := os.Stat(srcDir)
	if err != nil {
		return err
	}

	if info.Mode().Perm()&0o005 == 0o005 {
		return nil
	}

	if err := os.Chmod(srcDir, info.Mode().Perm()|0o055); err != nil {
		return errors.Wrap(err, "the directory is not readable by others and cannot be made so; run chmod go+rx on it")
	}

	return nil
}

// backup is a version moved aside by a forced publish: dir is the version
// itself, root the replaced-<uuidv7> entry that holds it.
type backup struct {
	root string
	dir  string
}

// moveAside renames an existing version to .staging/replaced-<uuidv7>/<name>/<version>,
// outside models/ so it is never listed. It returns a zero backup when there
// was nothing to move.
func moveAside(homePath, finalDir string) (backup, error) {
	rel, err := filepath.Rel(filepath.Join(homePath, "models"), finalDir)
	if err != nil {
		return backup{}, err
	}

	root, err := newStagingEntry(homePath, replacedPrefix)
	if err != nil {
		return backup{}, err
	}

	dir := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return backup{}, errors.Wrap(err, "create backup directory")
	}

	if err := os.Rename(finalDir, dir); err != nil {
		_ = os.RemoveAll(root)

		if os.IsNotExist(err) {
			return backup{}, nil
		}

		return backup{}, errors.Wrap(err, "move the existing version aside")
	}

	return backup{root: root, dir: dir}, nil
}

// moveToTrash renames dir to a disposable .staging/import-<uuidv7> entry. It
// returns "" when there was nothing to move.
func moveToTrash(homePath, dir string) (string, error) {
	trash, err := newStagingPath(homePath)
	if err != nil {
		return "", err
	}

	if err := os.Rename(dir, trash); err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}

		return "", errors.Wrap(err, "move the version out of models/")
	}

	return trash, nil
}

// newStagingPath names a disposable .staging/import-<uuidv7> entry.
func newStagingPath(homePath string) (string, error) {
	return newStagingEntry(homePath, stagingPrefix)
}

// newStagingEntry names .staging/<prefix><uuidv7>; the UUID carries its
// creation time, which residue cleanup reads instead of trusting mtimes.
func newStagingEntry(homePath, prefix string) (string, error) {
	root := filepath.Join(homePath, stagingDirName)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", errors.Wrap(err, "create staging directory")
	}

	id, err := uuid.NewV7()
	if err != nil {
		return "", err
	}

	return filepath.Join(root, prefix+id.String()), nil
}

// writePublishedModelYAML generates or completes srcDir/model.yaml and returns
// a function that puts back what was there before. size < 0 measures srcDir.
// A checksum record for model.yaml is kept in step with it; none is created,
// since the downloader only verifies files that have one.
func writePublishedModelYAML(srcDir, name, version string, size int64) (*ModelYAML, func(), error) {
	path := filepath.Join(srcDir, ModelYAMLFileName)
	sumPath := filepath.Join(srcDir, checksumRelPath(ModelYAMLFileName))
	noop := func() {}

	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, noop, errors.Wrap(err, "read model.yaml")
	}

	if size < 0 {
		if size, err = CalculateDirectorySize(srcDir); err != nil {
			return nil, noop, errors.Wrap(err, "calculate model size")
		}
	}

	meta, rendered, err := renderModelYAML(existing, name, version, size, time.Now(), completeModelYAML)
	if err != nil {
		return nil, noop, errors.Wrap(ErrInvalidArgument, err.Error())
	}

	if bytes.Equal(existing, rendered) {
		return meta, noop, nil
	}

	existingSum, err := os.ReadFile(sumPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, noop, errors.Wrap(err, "read model.yaml checksum")
	}

	if err := writeFileAtomic(path, rendered); err != nil {
		return nil, noop, errors.Wrap(err, "write model.yaml")
	}

	restore := func() {
		restoreFile(path, existing)

		if existingSum != nil {
			restoreFile(sumPath, existingSum)
		}
	}

	if existingSum != nil {
		if err := writeFileAtomic(sumPath, checksumRecordJSON(rendered)); err != nil {
			restore()

			return nil, noop, errors.Wrap(err, "write model.yaml checksum")
		}
	}

	return meta, restore, nil
}

// restoreFile puts back what path held; nil means it did not exist.
func restoreFile(path string, data []byte) {
	var err error
	if data == nil {
		err = os.Remove(path)
	} else {
		err = writeFileAtomic(path, data)
	}

	if err != nil {
		klog.Warningf("failed to restore %s: %v", path, err)
	}
}

func writeLatest(modelDir, version string) error {
	return writeFileAtomic(filepath.Join(modelDir, v1.LatestVersion), []byte(version))
}

// writeFileAtomic writes a sibling temp file and renames it over path, so a
// reader sees the old content or the new, never a truncated file.
func writeFileAtomic(path string, data []byte) error {
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp-"+uuid.NewString())

	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}

	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}

	if closeErr := f.Close(); err == nil {
		err = closeErr
	}

	if err == nil {
		err = os.Rename(tmp, path)
	}

	if err != nil {
		_ = os.Remove(tmp)
	}

	return err
}
