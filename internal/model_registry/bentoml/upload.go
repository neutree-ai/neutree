package bentoml

import (
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	"k8s.io/klog/v2"
)

// An upload session is a model directory sent file by file. It lives in
// .staging/upload-<uuidv7>/ on the store's own filesystem, so publishing it is
// a rename:
//
//	manifest.json        what the client declared
//	tree/<path>          the files, written in place at their final relative path
//	pending/<n>          present until file n is created through tus
//	state/<n>.sha256     resumable hash state of file n
//	completion.json      the last complete: its phase, progress and outcome
//
// Every file in tree/, every pending marker and completion.json are created
// with the session. Another replica then only ever opens names that exist, or
// existed, and an open revalidates them on NFS; a name created later could be
// hidden for up to a minute behind the NFS client's cache of failed lookups.
// Creating a file through tus removes its marker, which only one request can do.
//
// Once published, tree/ and state/ are gone and the manifest and completion
// record stay until cleanup, so a client polling the session reads the result.
const (
	uploadPrefix       = "upload-"
	uploadManifestName = "manifest.json"
	uploadTreeDir      = "tree"
	uploadPendingDir   = "pending"
	uploadStateDir     = "state"
	hashStateSuffix    = ".sha256"

	// layoutConcurrency bounds the small file operations run at once on a
	// session, such as creating its files or reading their progress.
	layoutConcurrency = 16

	// MaxUploadFiles bounds one manifest; a model directory has tens of files.
	MaxUploadFiles   = 10000
	maxUploadPathLen = 1024

	uploadBufferSize  = 1 << 20
	uploadBufferCount = 4

	// maxHashCatchUp, in checkpoints, bounds what a resumed write reads back
	// before it takes data; past it the hash is left to Complete, which
	// reports progress.
	maxHashCatchUp = 4
)

// hashCheckpointBytes is how much of a file a restart mid-write can make the
// next write, or Complete, read back. Each checkpoint syncs the file.
var hashCheckpointBytes int64 = 256 << 20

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

		return nil, errors.Wrap(err, "create upload session")
	}

	return s, nil
}

// layout creates every directory and file the session's reads open, so
// creating a file never recreates directories of a session deleted meanwhile.
func (s *UploadSession) layout() error {
	dirs := []string{filepath.Join(s.dir, uploadStateDir), filepath.Join(s.dir, uploadPendingDir)}
	for _, f := range s.Manifest.Files {
		dirs = append(dirs, filepath.Dir(s.dataPath(f.Path)))
	}

	if err := mkdirAllOnce(dirs); err != nil {
		return err
	}

	g := new(errgroup.Group)
	g.SetLimit(layoutConcurrency)

	for i, f := range s.Manifest.Files {
		g.Go(func() error {
			if err := createEmpty(s.dataPath(f.Path)); err != nil {
				return err
			}

			return createEmpty(s.pendingPath(i))
		})
	}

	if err := g.Wait(); err != nil {
		return err
	}

	// A placeholder Completion reads as no complete yet.
	placeholder, err := json.Marshal(UploadCompletion{Phase: UploadPhaseUploading})
	if err != nil {
		return err
	}

	if err := writeFileAtomic(s.completionPath(), placeholder); err != nil {
		return err
	}

	data, err := json.Marshal(s.Manifest)
	if err != nil {
		return err
	}

	// The manifest is written last: a directory without one is not a session.
	return writeFileAtomic(filepath.Join(s.dir, uploadManifestName), data)
}

// mkdirAllOnce creates each distinct directory of dirs.
func mkdirAllOnce(dirs []string) error {
	seen := make(map[string]bool, len(dirs))

	for _, d := range dirs {
		if seen[d] {
			continue
		}

		seen[d] = true

		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	return nil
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

func (s *UploadSession) pendingPath(index int) string {
	return filepath.Join(s.dir, uploadPendingDir, strconv.Itoa(index))
}

func createEmpty(p string) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}

	return f.Close()
}

// openable reports whether p exists by opening it, which on NFS revalidates a
// cached name where a stat may answer from the attribute cache.
func openable(p string) (bool, error) {
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}

		return false, err
	}

	return true, f.Close()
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

	// The file is already there, empty; removing the marker is what creates
	// it, and of two requests only one removes it.
	err = os.Remove(s.pendingPath(index))
	if err == nil || !os.IsNotExist(err) {
		return err
	}

	if ok, err := openable(filepath.Join(s.dir, uploadManifestName)); err != nil {
		return err
	} else if !ok {
		return errors.Wrapf(ErrUploadNotFound, "%s", s.Manifest.ID)
	}

	return errors.Wrapf(ErrUploadFileExists, "%s", f.Path)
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

	// Data is only written to a created file.
	if info.Size() > 0 {
		return info.Size(), true, nil
	}

	pending, err := openable(s.pendingPath(index))

	return 0, !pending, err
}

// Status reports every file's progress, for a client resuming after a reload.
func (s *UploadSession) Status() ([]UploadFileStatus, error) {
	out := make([]UploadFileStatus, len(s.Manifest.Files))

	g := new(errgroup.Group)
	g.SetLimit(layoutConcurrency)

	for i, f := range s.Manifest.Files {
		g.Go(func() error {
			offset, created, err := s.FileOffset(i)
			if err != nil {
				return err
			}

			out[i] = UploadFileStatus{
				Index: i, Path: f.Path, Size: f.Size, Created: created, Offset: offset,
				Complete: created && offset == f.Size,
			}

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, err
	}

	return out, nil
}

// WriteAt writes src into file index at offset, which the caller has checked
// against FileOffset. It writes by offset rather than appending, so a size read
// short can never duplicate data.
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

	h := s.resumeHash(index, offset)

	var (
		checkpoint func(int64)
		saver      *hashSaver
	)

	if h == nil {
		s.dropHashState(index)
	} else {
		saver = newHashSaver(
			func() error { return syncData(out) },
			func(st hashState) error { return s.writeHashState(index, st) },
			func(err error) {
				klog.Warningf("upload %s: failed to save hash state of %s: %v", s.Manifest.ID, f.Path, err)
			},
		)

		checkpoint = func(hashed int64) {
			// The state is copied here, where it matches offset+hashed; the sync
			// and the save run behind the write.
			if st, err := snapshotHash(offset+hashed, h); err == nil {
				saver.offer(st)
			}
		}
	}

	n, hashed, err := pipelinedWrite(out, offset, src, h, checkpoint)

	// The last checkpoint finishes before the file is closed and before the
	// final save, so it can neither sync a closed file nor overwrite a newer state.
	if saver != nil {
		saver.close()
	}

	// On NFS a failed write-back may only surface at close.
	closeErr := out.Close()
	if err == nil {
		err = closeErr
	}

	// After a failed write the last checkpoint stands: it covers only synced data.
	if h != nil && hashed && closeErr == nil {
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
func pipelinedWrite(out *os.File, offset int64, src io.Reader, h hash.Hash, checkpoint func(hashed int64)) (int64, bool, error) {
	free := make(chan []byte, uploadBufferCount)
	for range uploadBufferCount {
		free <- make([]byte, uploadBufferSize)
	}

	toHash := make(chan []byte, uploadBufferCount)
	hashDone := make(chan struct{})

	go func() {
		defer close(hashDone)

		var hashed, saved int64

		for b := range toHash {
			if h != nil {
				h.Write(b)
				hashed += int64(len(b))
			}

			free <- b[:cap(b)]

			if checkpoint != nil && hashed-saved >= hashCheckpointBytes {
				checkpoint(hashed)
				saved = hashed
			}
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

// savedHash returns the saved hash of file index and the offset it covers, or
// nil when there is none.
func (s *UploadSession) savedHash(index int) (hash.Hash, int64) {
	data, err := os.ReadFile(s.hashStatePath(index))
	if err != nil {
		return nil, 0
	}

	var st hashState
	if json.Unmarshal(data, &st) != nil || st.Offset < 0 {
		return nil, 0
	}

	h := sha256.New()

	u, ok := h.(encoding.BinaryUnmarshaler)
	if !ok || u.UnmarshalBinary(st.State) != nil {
		return nil, 0
	}

	return h, st.Offset
}

// resumeHash returns the hash of the first offset bytes of file index: the
// saved one, caught up by reading the file when it stops short. nil when no
// saved hash ends at or before offset, or the gap is too large to read inline.
func (s *UploadSession) resumeHash(index int, offset int64) hash.Hash {
	if offset == 0 {
		return sha256.New()
	}

	h, at := s.savedHash(index)
	if h == nil || at > offset || offset-at > maxHashCatchUp*hashCheckpointBytes {
		return nil
	}

	if at < offset {
		if err := s.hashRange(context.Background(), index, at, offset, h, nil); err != nil {
			return nil
		}
	}

	return h
}

// hashRange feeds bytes [from, to) of file index into h.
func (s *UploadSession) hashRange(ctx context.Context, index int, from, to int64, h hash.Hash, done *atomic.Int64) error {
	in, err := os.Open(s.dataPath(s.Manifest.Files[index].Path))
	if err != nil {
		return err
	}
	defer in.Close()

	r := &progressReader{ctx: ctx, r: io.NewSectionReader(in, from, to-from), done: done}

	n, err := io.CopyBuffer(h, r, make([]byte, uploadBufferSize))
	if err == nil && n != to-from {
		err = io.ErrUnexpectedEOF
	}

	return err
}

// syncData flushes a data file to the store; tests replace it to make it slow.
var syncData = (*os.File).Sync

// hashSaver saves hash checkpoints behind a running write. Each save follows a
// sync of the data file, so the saved hash never runs ahead of durable data.
type hashSaver struct {
	sync  func() error
	save  func(hashState) error
	onErr func(error)

	next chan hashState
	done chan struct{}
}

func newHashSaver(sync func() error, save func(hashState) error, onErr func(error)) *hashSaver {
	c := &hashSaver{sync: sync, save: save, onErr: onErr, next: make(chan hashState, 1), done: make(chan struct{})}

	go c.run()

	return c
}

func (c *hashSaver) run() {
	defer close(c.done)

	for st := range c.next {
		// The state covers only bytes written before it was taken, so this sync
		// covers them too.
		err := c.sync()
		if err == nil {
			err = c.save(st)
		}

		if err != nil {
			c.onErr(err)
		}
	}
}

// offer queues st, replacing a checkpoint not yet started. It never blocks; it
// must not be called concurrently or after close.
func (c *hashSaver) offer(st hashState) {
	for {
		select {
		case c.next <- st:
			return
		default:
		}

		select {
		case <-c.next:
		default:
		}
	}
}

// close waits for the running checkpoint and the one queued behind it.
func (c *hashSaver) close() {
	close(c.next)
	<-c.done
}

// snapshotHash copies the state of h, the hash of the first offset bytes.
func snapshotHash(offset int64, h hash.Hash) (hashState, error) {
	m, ok := h.(encoding.BinaryMarshaler)
	if !ok {
		return hashState{}, errors.New("hash state cannot be saved")
	}

	state, err := m.MarshalBinary()
	if err != nil {
		return hashState{}, err
	}

	return hashState{Offset: offset, State: state}, nil
}

// saveHashState persists the hash on the store, so a resume served after a
// restart, or by another replica, continues it.
func (s *UploadSession) saveHashState(index int, offset int64, h hash.Hash) error {
	st, err := snapshotHash(offset, h)
	if err != nil {
		return err
	}

	return s.writeHashState(index, st)
}

func (s *UploadSession) writeHashState(index int, st hashState) error {
	data, err := json.Marshal(st)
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

// writeChecksumRecords writes the checksum record of every file into tree.
func writeChecksumRecords(tree string, files []UploadFile, sums []string) error {
	paths := make([]string, len(files))
	dirs := make([]string, len(files))

	for i, f := range files {
		paths[i] = filepath.Join(tree, checksumRelPath(filepath.FromSlash(f.Path)))
		dirs[i] = filepath.Dir(paths[i])
	}

	if err := mkdirAllOnce(dirs); err != nil {
		return errors.Wrap(err, "write checksum")
	}

	g := new(errgroup.Group)
	g.SetLimit(layoutConcurrency)

	for i := range files {
		g.Go(func() error {
			return writeFileAtomic(paths[i], checksumRecordOf(sums[i]))
		})
	}

	return errors.Wrap(g.Wait(), "write checksum")
}

// Delete removes the session. It is first renamed to a disposable staging
// entry, so concurrent requests stop finding it at once even when deleting a
// large tree takes a while.
func (s *UploadSession) Delete() error {
	remove, err := s.Detach()
	if err != nil {
		return err
	}

	return remove()
}

// Detach moves the session out of the uploads directory, so that requests
// opening it or its files by path no longer find it, and returns a func that
// removes it.
func (s *UploadSession) Detach() (remove func() error, err error) {
	trash, err := moveToTrash(s.home, s.dir)
	if err != nil {
		return nil, err
	}

	if trash == "" {
		return nil, errors.Wrapf(ErrUploadNotFound, "%s", s.Manifest.ID)
	}

	return func() error { return os.RemoveAll(trash) }, nil
}

// discard moves dir to the trash and removes it there; found is false when
// dir did not exist.
func discard(homePath, dir string) (found bool, err error) {
	trash, err := moveToTrash(homePath, dir)
	if err != nil || trash == "" {
		return false, err
	}

	return true, os.RemoveAll(trash)
}
