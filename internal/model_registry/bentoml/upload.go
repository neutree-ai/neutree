package bentoml

import (
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	"k8s.io/klog/v2"
)

// An upload session is a model directory sent file by file. It lives in
// .staging/upload-<uuidv7>/ on the store's own filesystem, so publishing it is
// a rename:
//
//	manifest.json        what the client declared
//	tree/<path>          the files, written in place at their final relative path
//	state/<n>.sha256     resumable hash state of file n
const (
	uploadPrefix       = "upload-"
	uploadManifestName = "manifest.json"
	uploadTreeDir      = "tree"
	uploadStateDir     = "state"
	hashStateSuffix    = ".sha256"

	// MaxUploadFiles bounds one manifest; a model directory has tens of files.
	MaxUploadFiles   = 10000
	maxUploadPathLen = 1024

	uploadBufferSize  = 1 << 20
	uploadBufferCount = 4
)

var (
	ErrUploadNotFound = errors.New("upload session not found")
	// ErrUploadIncomplete is returned by Complete while a file is missing or short.
	ErrUploadIncomplete = errors.New("upload session is incomplete")
	// ErrUploadFileExists refuses to create a file twice; the client resumes it instead.
	ErrUploadFileExists = errors.New("file was already created in this upload session")
)

type UploadFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type UploadManifest struct {
	ID        string       `json:"id"`
	Workspace string       `json:"workspace"`
	Registry  string       `json:"registry"`
	Name      string       `json:"name"`
	Version   string       `json:"version"`
	Force     bool         `json:"force"`
	Files     []UploadFile `json:"files"`
	CreatedAt time.Time    `json:"created_at"`
}

type UploadSession struct {
	Manifest UploadManifest
	dir      string
	home     string
}

type UploadFileStatus struct {
	Index    int    `json:"index"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Created  bool   `json:"created"`
	Offset   int64  `json:"offset"`
	Complete bool   `json:"complete"`
}

type UploadResult struct {
	Model    *ModelYAML
	Warnings []Problem
	// Rehashed lists files whose streaming hash was lost and that were read back.
	Rehashed []string
}

// reservedUploadDirs are top-level names a client may not write: the checksum
// records are ours, and publishing deletes .cache.
var reservedUploadDirs = []string{".neutree", hfCacheDirName}

// ValidateUploadFiles accepts slash-separated relative paths that stay inside
// the model directory, appear once, and do not collide with a directory.
func ValidateUploadFiles(files []UploadFile) error {
	if len(files) == 0 {
		return errors.Wrap(ErrInvalidArgument, "files must not be empty")
	}

	if len(files) > MaxUploadFiles {
		return errors.Wrapf(ErrInvalidArgument, "at most %d files can be uploaded at once", MaxUploadFiles)
	}

	seen := make(map[string]bool, len(files))
	dirs := map[string]bool{}

	for _, f := range files {
		if err := validateUploadPath(f.Path); err != nil {
			return err
		}

		if f.Size < 0 {
			return errors.Wrapf(ErrInvalidArgument, "file %q has a negative size", f.Path)
		}

		if seen[f.Path] {
			return errors.Wrapf(ErrInvalidArgument, "file %q is listed twice", f.Path)
		}

		seen[f.Path] = true

		for d := path.Dir(f.Path); d != "."; d = path.Dir(d) {
			dirs[d] = true
		}
	}

	for p := range seen {
		if dirs[p] {
			return errors.Wrapf(ErrInvalidArgument, "%q is listed as a file and used as a directory", p)
		}
	}

	return nil
}

func validateUploadPath(p string) error {
	switch {
	case p == "" || len(p) > maxUploadPathLen:
		return errors.Wrapf(ErrInvalidArgument, "file path %q is empty or too long", p)
	case strings.ContainsAny(p, "\\\x00"):
		return errors.Wrapf(ErrInvalidArgument, "file path %q contains a backslash or NUL", p)
	case strings.HasPrefix(p, "/") || path.Clean(p) != p || p == "." || p == ".." || strings.HasPrefix(p, "../"):
		return errors.Wrapf(ErrInvalidArgument, "file path %q must be a clean relative path inside the model directory", p)
	}

	top, _, _ := strings.Cut(p, "/")
	for _, r := range reservedUploadDirs {
		if top == r {
			return errors.Wrapf(ErrInvalidArgument, "file path %q is under the reserved directory %s", p, r)
		}
	}

	return nil
}

// CreateUploadSession validates m, refuses an existing version unless m.Force,
// and lays out the session directory. Name and version are stored lowercased.
func CreateUploadSession(homePath string, m UploadManifest) (*UploadSession, error) {
	name, version, err := ValidateNameVersion(m.Name, m.Version)
	if err != nil {
		return nil, err
	}

	if err := ValidateUploadFiles(m.Files); err != nil {
		return nil, err
	}

	if !m.Force && exists(ModelDir(homePath, name, version)) {
		return nil, errors.Wrapf(ErrModelExists, "model %s:%s", name, version)
	}

	dir, err := newStagingEntry(homePath, uploadPrefix)
	if err != nil {
		return nil, err
	}

	m.ID = strings.TrimPrefix(filepath.Base(dir), uploadPrefix)
	m.Name, m.Version = name, version
	m.CreatedAt = time.Now().UTC()

	s := &UploadSession{Manifest: m, dir: dir, home: homePath}
	if err := s.layout(); err != nil {
		_ = os.RemoveAll(dir)

		return nil, err
	}

	return s, nil
}

// layout creates every parent directory up front, so creating a file never
// recreates directories of a session deleted meanwhile.
func (s *UploadSession) layout() error {
	if err := os.MkdirAll(filepath.Join(s.dir, uploadStateDir), 0o755); err != nil {
		return errors.Wrap(err, "create upload session")
	}

	for _, f := range s.Manifest.Files {
		if err := os.MkdirAll(filepath.Dir(s.dataPath(f.Path)), 0o755); err != nil {
			return errors.Wrap(err, "create upload session")
		}
	}

	data, err := json.Marshal(s.Manifest)
	if err != nil {
		return err
	}

	// The manifest is written last: a directory without one is not a session.
	return writeFileAtomic(filepath.Join(s.dir, uploadManifestName), data)
}

// OpenUploadSession reads the session id names. Only a UUID is accepted, so the
// id can never address anything outside .staging/.
func OpenUploadSession(homePath, id string) (*UploadSession, error) {
	if _, err := uuid.Parse(id); err != nil || strings.ToLower(id) != id {
		return nil, errors.Wrapf(ErrUploadNotFound, "%q", id)
	}

	dir := filepath.Join(homePath, stagingDirName, uploadPrefix+id)

	data, err := os.ReadFile(filepath.Join(dir, uploadManifestName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errors.Wrapf(ErrUploadNotFound, "%s", id)
		}

		return nil, err
	}

	s := &UploadSession{dir: dir, home: homePath}
	if err := json.Unmarshal(data, &s.Manifest); err != nil {
		return nil, errors.Wrapf(err, "read upload session %s", id)
	}

	return s, nil
}

func (s *UploadSession) dataPath(rel string) string {
	return filepath.Join(s.dir, uploadTreeDir, filepath.FromSlash(rel))
}

func (s *UploadSession) hashStatePath(index int) string {
	return filepath.Join(s.dir, uploadStateDir, fmt.Sprintf("%d%s", index, hashStateSuffix))
}

// FileIndex finds a manifest entry by path.
func (s *UploadSession) FileIndex(rel string) (int, bool) {
	for i, f := range s.Manifest.Files {
		if f.Path == rel {
			return i, true
		}
	}

	return 0, false
}

func (s *UploadSession) file(index int) (UploadFile, error) {
	if index < 0 || index >= len(s.Manifest.Files) {
		return UploadFile{}, errors.Wrapf(ErrUploadNotFound, "file %d of upload %s", index, s.Manifest.ID)
	}

	return s.Manifest.Files[index], nil
}

// CreateFile creates file index empty. A file is created once; after that the
// client resumes it.
func (s *UploadSession) CreateFile(index int) error {
	f, err := s.file(index)
	if err != nil {
		return err
	}

	out, err := os.OpenFile(s.dataPath(f.Path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		switch {
		case os.IsExist(err):
			return errors.Wrapf(ErrUploadFileExists, "%s", f.Path)
		case os.IsNotExist(err):
			return errors.Wrapf(ErrUploadNotFound, "%s", s.Manifest.ID)
		}

		return err
	}

	return out.Close()
}

// FileOffset opens the file and reads its size from the open handle. On NFS
// the open revalidates cached attributes, which a bare stat may serve stale,
// and a stale (short) size would make a resumed upload write a range twice.
func (s *UploadSession) FileOffset(index int) (int64, bool, error) {
	f, err := s.file(index)
	if err != nil {
		return 0, false, err
	}

	in, err := os.Open(s.dataPath(f.Path))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, false, nil
		}

		return 0, false, err
	}
	defer in.Close()

	info, err := in.Stat()
	if err != nil {
		return 0, false, err
	}

	return info.Size(), true, nil
}

// Status reports every file's progress, for a client resuming after a reload.
func (s *UploadSession) Status() ([]UploadFileStatus, error) {
	out := make([]UploadFileStatus, 0, len(s.Manifest.Files))

	for i, f := range s.Manifest.Files {
		offset, created, err := s.FileOffset(i)
		if err != nil {
			return nil, err
		}

		out = append(out, UploadFileStatus{
			Index: i, Path: f.Path, Size: f.Size, Created: created, Offset: offset,
			Complete: created && offset == f.Size,
		})
	}

	return out, nil
}

// WriteAt writes src into file index at offset, which the caller has checked
// against FileOffset. It writes by offset rather than appending, so a size read
// short can never duplicate data. The file is hashed while it is written; the
// hash continues only from the exact offset it stopped at, and any other start
// drops it for Complete to recompute.
func (s *UploadSession) WriteAt(index int, offset int64, src io.Reader) (int64, error) {
	f, err := s.file(index)
	if err != nil {
		return 0, err
	}

	out, err := os.OpenFile(s.dataPath(f.Path), os.O_WRONLY, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, errors.Wrapf(ErrUploadNotFound, "%s", f.Path)
		}

		return 0, err
	}

	h := s.loadHashState(index, offset)
	if h == nil {
		s.dropHashState(index)
	}

	n, hashed, err := pipelinedWrite(out, offset, src, h)

	// On NFS a failed write-back may only surface at close.
	closeErr := out.Close()
	if err == nil {
		err = closeErr
	}

	switch {
	case h == nil:
	case !hashed || closeErr != nil:
		s.dropHashState(index)
	default:
		if saveErr := s.saveHashState(index, offset+n, h); saveErr != nil {
			klog.Warningf("upload %s: failed to save hash state of %s: %v", s.Manifest.ID, f.Path, saveErr)
			s.dropHashState(index)
		}
	}

	return n, err
}

// pipelinedWrite copies src to out at offset and, when h is set, hashes the
// same bytes on another goroutine so hashing overlaps the disk write. hashed
// is false if a write failed and h no longer matches the file.
func pipelinedWrite(out *os.File, offset int64, src io.Reader, h hash.Hash) (int64, bool, error) {
	free := make(chan []byte, uploadBufferCount)
	for range uploadBufferCount {
		free <- make([]byte, uploadBufferSize)
	}

	toHash := make(chan []byte, uploadBufferCount)
	hashDone := make(chan struct{})

	go func() {
		defer close(hashDone)

		for b := range toHash {
			if h != nil {
				h.Write(b)
			}

			free <- b[:cap(b)]
		}
	}()

	var (
		written int64
		err     error
		hashed  = true
	)

	for {
		buf := <-free

		nr, rerr := io.ReadFull(src, buf)
		if nr > 0 {
			nw, werr := out.WriteAt(buf[:nr], offset+written)
			written += int64(nw)

			if werr != nil {
				hashed = false
				err = werr

				free <- buf

				break
			}

			toHash <- buf[:nr]
		} else {
			free <- buf
		}

		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}

		if rerr != nil {
			err = rerr

			break
		}
	}

	close(toHash)
	<-hashDone

	return written, hashed, err
}

type hashState struct {
	Offset int64  `json:"offset"`
	State  []byte `json:"state"`
}

// loadHashState returns the hash of the first offset bytes, or nil when no
// saved state stops exactly there.
func (s *UploadSession) loadHashState(index int, offset int64) hash.Hash {
	h := sha256.New()
	if offset == 0 {
		return h
	}

	data, err := os.ReadFile(s.hashStatePath(index))
	if err != nil {
		return nil
	}

	var st hashState
	if json.Unmarshal(data, &st) != nil || st.Offset != offset {
		return nil
	}

	u, ok := h.(encoding.BinaryUnmarshaler)
	if !ok || u.UnmarshalBinary(st.State) != nil {
		return nil
	}

	return h
}

// saveHashState persists the hash on the store, so a resume served after a
// restart, or by another replica, continues it.
func (s *UploadSession) saveHashState(index int, offset int64, h hash.Hash) error {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return errors.New("hash state cannot be saved")
	}

	state, err := m.MarshalBinary()
	if err != nil {
		return err
	}

	data, err := json.Marshal(hashState{Offset: offset, State: state})
	if err != nil {
		return err
	}

	return writeFileAtomic(s.hashStatePath(index), data)
}

func (s *UploadSession) dropHashState(index int) {
	if err := os.Remove(s.hashStatePath(index)); err != nil && !os.IsNotExist(err) {
		klog.Warningf("upload %s: failed to remove hash state %d: %v", s.Manifest.ID, index, err)
	}
}

// fileSum returns the sha256 of a complete file from its saved state, reading
// the file back only when the state does not cover all of it.
func (s *UploadSession) fileSum(index int, size int64) (string, bool, error) {
	if h := s.loadHashState(index, size); h != nil {
		return hex.EncodeToString(h.Sum(nil)), false, nil
	}

	in, err := os.Open(s.dataPath(s.Manifest.Files[index].Path))
	if err != nil {
		return "", false, err
	}
	defer in.Close()

	h := sha256.New()
	if _, err := io.CopyBuffer(h, in, make([]byte, uploadBufferSize)); err != nil {
		return "", false, err
	}

	return hex.EncodeToString(h.Sum(nil)), true, nil
}

// Complete publishes a session whose files are all in full: it fills in any
// lost hashes, checks the directory as an inbox import does, writes the
// checksum records `neutree-cli model push` writes, and publishes. The session
// is gone on success; on failure it is kept so the caller can retry or delete.
func (s *UploadSession) Complete(ctx context.Context, force bool) (*UploadResult, error) {
	if err := s.checkComplete(); err != nil {
		return nil, err
	}

	tree := filepath.Join(s.dir, uploadTreeDir)

	report, err := CheckModelDir(ctx, tree, CheckOptions{Deep: true})
	if err != nil {
		return nil, err
	}

	if !report.Ready() {
		return nil, &CheckFailedError{Problems: report.Problems}
	}

	result := &UploadResult{Warnings: report.Warnings()}

	for i, f := range s.Manifest.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		sum, rehashed, err := s.fileSum(i, f.Size)
		if err != nil {
			return nil, errors.Wrapf(err, "hash %s", f.Path)
		}

		if rehashed {
			result.Rehashed = append(result.Rehashed, f.Path)
		}

		if err := writeChecksumRecord(tree, f.Path, sum); err != nil {
			return nil, err
		}
	}

	m := s.Manifest

	meta, err := publishModel(s.home, tree, m.Name, m.Version, report.SizeBytes, force || m.Force)
	if err != nil {
		return nil, err
	}

	result.Model = meta

	if err := s.Delete(); err != nil {
		klog.Warningf("upload %s is published but its staging directory was not removed: %v", m.ID, err)
	}

	return result, nil
}

func (s *UploadSession) checkComplete() error {
	var missing []string

	for i, f := range s.Manifest.Files {
		offset, created, err := s.FileOffset(i)
		if err != nil {
			return err
		}

		if !created || offset != f.Size {
			missing = append(missing, f.Path)
		}
	}

	if len(missing) > 0 {
		return errors.Wrapf(ErrUploadIncomplete, "%d of %d files are not fully uploaded, e.g. %s",
			len(missing), len(s.Manifest.Files), missing[0])
	}

	return nil
}

func writeChecksumRecord(tree, rel, sum string) error {
	data, err := json.Marshal(checksumRecord{Algorithm: "sha256", Hash: sum})
	if err != nil {
		return err
	}

	p := filepath.Join(tree, checksumRelPath(filepath.FromSlash(rel)))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return errors.Wrap(err, "write checksum")
	}

	return errors.Wrap(writeFileAtomic(p, data), "write checksum")
}

// Delete removes the session. It is first renamed to a disposable staging
// entry, so concurrent requests stop finding it at once even when deleting a
// large tree takes a while.
func (s *UploadSession) Delete() error {
	trash, err := moveToTrash(s.home, s.dir)
	if err != nil {
		return err
	}

	if trash == "" {
		return errors.Wrapf(ErrUploadNotFound, "%s", s.Manifest.ID)
	}

	return os.RemoveAll(trash)
}
