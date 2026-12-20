package bentoml

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"
	"golang.org/x/sync/errgroup"
	"k8s.io/klog/v2"
)

const (
	uploadCompletionName = "completion.json"

	// CompleteConcurrency bounds how many files a complete reads back at once.
	// Without SHA instructions hashing is CPU-bound near 65MB/s per core, so
	// files in parallel scale with cores; four leaves the API server room to
	// serve other requests and keeps the readers on a shared store bounded.
	CompleteConcurrency = 4

	// CompleteHeartbeat is how often a running complete rewrites its record,
	// so its progress shows on every replica.
	CompleteHeartbeat = 10 * time.Second
	// heartbeatStopTimeout bounds the wait for a progress write hung on storage.
	heartbeatStopTimeout = time.Minute
)

type UploadPhase string

const (
	UploadPhaseUploading  UploadPhase = "uploading"
	UploadPhaseCompleting UploadPhase = "completing"
	UploadPhaseCompleted  UploadPhase = "completed"
	UploadPhaseFailed     UploadPhase = "failed"
)

type CompleteStep string

const (
	CompleteStepChecking   CompleteStep = "checking"
	CompleteStepHashing    CompleteStep = "hashing"
	CompleteStepPublishing CompleteStep = "publishing"
)

// UploadFailure is why a complete failed, in the shape of an error response.
type UploadFailure struct {
	Reason   string    `json:"reason"`
	Message  string    `json:"message"`
	Problems []Problem `json:"problems,omitempty"`
}

// UploadCompletion is completion.json: the last complete of a session.
type UploadCompletion struct {
	Phase UploadPhase  `json:"phase"`
	Step  CompleteStep `json:"step,omitempty"`
	Force bool         `json:"force"`
	// Owner names the process running the complete, "<host>/<instance>".
	Owner      string     `json:"owner,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	// HashBytes is how much has to be read back because its streaming hash was
	// lost; HashedBytes how much of it has been.
	HashBytes   int64          `json:"hash_bytes"`
	HashedBytes int64          `json:"hashed_bytes"`
	Rehashed    []string       `json:"rehashed,omitempty"`
	Warnings    []Problem      `json:"warnings,omitempty"`
	Failure     *UploadFailure `json:"failure,omitempty"`
}

type UploadResult struct {
	Model    *ModelYAML
	Warnings []Problem
	// Rehashed lists files whose streaming hash was lost and that were read back.
	Rehashed []string
}

func (s *UploadSession) completionPath() string {
	return filepath.Join(s.dir, uploadCompletionName)
}

// Completion reads the session's completion record; nil if it was never
// completed. A new session's placeholder record reads as nil too.
func (s *UploadSession) Completion() (*UploadCompletion, error) {
	data, err := os.ReadFile(s.completionPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}

		return nil, err
	}

	var rec UploadCompletion
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, errors.Wrapf(err, "read completion of upload %s", s.Manifest.ID)
	}

	if rec.Phase == "" || rec.Phase == UploadPhaseUploading {
		return nil, nil
	}

	return &rec, nil
}

// IsPublished reports whether rec, the session's completion record, shows the
// session published. A complete that died with its record at the publishing
// step is done if the tree has left for models/.
func (s *UploadSession) IsPublished(rec *UploadCompletion) bool {
	if rec == nil {
		return false
	}

	return rec.Phase == UploadPhaseCompleted ||
		rec.Phase == UploadPhaseCompleting && rec.Step == CompleteStepPublishing && s.treeGone()
}

func (s *UploadSession) treeGone() bool {
	_, err := os.Lstat(filepath.Join(s.dir, uploadTreeDir))

	return os.IsNotExist(err)
}

// Completion is a complete in progress. Its record is rewritten every
// CompleteHeartbeat with the progress so far.
type Completion struct {
	s      *UploadSession
	mu     sync.Mutex
	rec    UploadCompletion
	hashed atomic.Int64
}

// BeginComplete checks what can be checked at once, that every file is in full
// and the version is free unless forced, and records the complete as started,
// so the session reports it before Run gets going. force is final: the caller
// includes the manifest's.
func (s *UploadSession) BeginComplete(owner string, force bool) (*Completion, error) {
	if !force && exists(ModelDir(s.home, s.Manifest.Name, s.Manifest.Version)) {
		return nil, errors.Wrapf(ErrModelExists, "model %s:%s", s.Manifest.Name, s.Manifest.Version)
	}

	if err := s.checkComplete(); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	c := &Completion{
		s: s,
		rec: UploadCompletion{
			Phase: UploadPhaseCompleting, Step: CompleteStepChecking, Force: force,
			Owner: owner, StartedAt: now, UpdatedAt: now,
		},
	}

	if err := c.save(); err != nil {
		return nil, errors.Wrap(err, "record the complete")
	}

	return c, nil
}

// Force reports whether the complete replaces an existing version.
func (c *Completion) Force() bool {
	return c.rec.Force
}

func (c *Completion) save() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.rec.UpdatedAt = time.Now().UTC()
	c.rec.HashedBytes = c.hashed.Load()

	data, err := json.Marshal(c.rec)
	if err != nil {
		return err
	}

	return writeFileAtomic(c.s.completionPath(), data)
}

func (c *Completion) update(f func(*UploadCompletion)) error {
	c.mu.Lock()
	f(&c.rec)
	c.mu.Unlock()

	return c.save()
}

// startHeartbeat rewrites the record every CompleteHeartbeat. stop waits for
// the last heartbeat, so the final record is never overwritten by a late one.
func (c *Completion) startHeartbeat() (stop func()) {
	quit := make(chan struct{})
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)

		ticker := time.NewTicker(CompleteHeartbeat)
		defer ticker.Stop()

		for {
			select {
			case <-quit:
				return
			case <-ticker.C:
				if err := c.save(); err != nil {
					klog.Warningf("upload %s: failed to record complete progress: %v", c.s.Manifest.ID, err)
				}
			}
		}
	}()

	return func() {
		close(quit)

		select {
		case <-stopped:
		case <-time.After(heartbeatStopTimeout):
			klog.Warningf("upload %s: a progress write is still hanging", c.s.Manifest.ID)
		}
	}
}

// Run checks the tree as an inbox import does, fills in lost hashes, writes
// the checksum records `neutree-cli model push` writes, and publishes. On
// success the record says completed and the tree is gone; on failure the
// session is kept and the caller records why with Fail. beforePublish, if set,
// is a last chance to refuse, e.g. when the version became in use meanwhile.
func (c *Completion) Run(ctx context.Context, beforePublish func() error) (*UploadResult, error) {
	result, err := c.run(ctx, beforePublish)
	if err != nil {
		return nil, err
	}

	if err := c.update(func(r *UploadCompletion) {
		finished := time.Now().UTC()
		r.Phase, r.Step, r.FinishedAt = UploadPhaseCompleted, "", &finished
	}); err != nil {
		klog.Warningf("upload %s is published but its completion was not recorded: %v", c.s.Manifest.ID, err)
	}

	return result, nil
}

func (c *Completion) run(ctx context.Context, beforePublish func() error) (*UploadResult, error) {
	stop := c.startHeartbeat()
	defer stop()

	s := c.s
	tree := filepath.Join(s.dir, uploadTreeDir)

	report, err := CheckModelDir(ctx, tree, CheckOptions{Deep: true})
	if err != nil {
		return nil, err
	}

	if !report.Ready() {
		return nil, &CheckFailedError{Problems: report.Problems}
	}

	result := &UploadResult{Warnings: report.Warnings()}

	saved, err := s.savedHashes(ctx)
	if err != nil {
		return nil, err
	}

	if err := c.update(func(r *UploadCompletion) {
		r.Step, r.Warnings, r.HashBytes = CompleteStepHashing, result.Warnings, s.bytesToRehash(saved)
	}); err != nil {
		return nil, errors.Wrap(err, "record the complete")
	}

	sums, rehashed, err := s.fileSums(ctx, saved, &c.hashed)
	if err != nil {
		return nil, err
	}

	result.Rehashed = rehashed

	if err := writeChecksumRecords(tree, s.Manifest.Files, sums); err != nil {
		return nil, err
	}

	if beforePublish != nil {
		if err := beforePublish(); err != nil {
			return nil, err
		}
	}

	// Recorded before the rename, so a process dying right after it is still
	// seen to have published.
	if err := c.update(func(r *UploadCompletion) {
		r.Step, r.Rehashed = CompleteStepPublishing, rehashed
	}); err != nil {
		return nil, errors.Wrap(err, "record the complete")
	}

	// The caller's hold on the session may have ended while recording the step;
	// after the rename the publish cannot be undone.
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}

	m := s.Manifest

	meta, err := publishModel(s.home, tree, m.Name, m.Version, report.SizeBytes, c.rec.Force)
	if err != nil {
		if meta == nil {
			return nil, err
		}

		// The tree is already renamed into the store, so the model is published.
		klog.Warningf("upload %s: %v", m.ID, err)
	}

	result.Model = meta

	for _, d := range []string{uploadStateDir, uploadPendingDir} {
		if err := os.RemoveAll(filepath.Join(s.dir, d)); err != nil {
			klog.Warningf("upload %s: failed to remove its %s directory: %v", m.ID, d, err)
		}
	}

	return result, nil
}

// Withdraw takes back a complete that never ran, so the session reads as
// uploading again.
func (c *Completion) Withdraw() error {
	data, err := json.Marshal(UploadCompletion{Phase: UploadPhaseUploading})
	if err != nil {
		return err
	}

	return writeFileAtomic(c.s.completionPath(), data)
}

// Fail records why the complete failed. The session can be completed again.
func (c *Completion) Fail(f UploadFailure) {
	if err := c.update(func(r *UploadCompletion) {
		finished := time.Now().UTC()
		r.Phase, r.FinishedAt, r.Failure = UploadPhaseFailed, &finished, &f
	}); err != nil {
		klog.Warningf("upload %s: failed to record that its complete failed: %v", c.s.Manifest.ID, err)
	}
}

func (s *UploadSession) checkComplete() error {
	status, err := s.Status()
	if err != nil {
		return err
	}

	var missing []string

	for _, f := range status {
		if !f.Complete {
			missing = append(missing, f.Path)
		}
	}

	if len(missing) > 0 {
		return errors.Wrapf(ErrUploadIncomplete, "%d of %d files are not fully uploaded, e.g. %s",
			len(missing), len(s.Manifest.Files), missing[0])
	}

	return nil
}

// savedHash is the hash of the first at bytes of a file.
type savedHash struct {
	h  hash.Hash
	at int64
}

// usableSavedHash returns the saved hash of file index, or a new hash at 0
// when there is none or it runs past the file's size.
func (s *UploadSession) usableSavedHash(index int) savedHash {
	h, at := s.savedHash(index)
	if h == nil || at > s.Manifest.Files[index].Size {
		return savedHash{h: sha256.New()}
	}

	return savedHash{h: h, at: at}
}

// savedHashes loads the usable saved hash of every file.
func (s *UploadSession) savedHashes(ctx context.Context) ([]savedHash, error) {
	saved := make([]savedHash, len(s.Manifest.Files))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(layoutConcurrency)

	for i := range s.Manifest.Files {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}

			saved[i] = s.usableSavedHash(i)

			return nil
		})
	}

	return saved, g.Wait()
}

func (s *UploadSession) bytesToRehash(saved []savedHash) int64 {
	var n int64

	for i, f := range s.Manifest.Files {
		n += f.Size - saved[i].at
	}

	return n
}

// fileSums hashes up to CompleteConcurrency files at once; done counts the
// bytes read back.
func (s *UploadSession) fileSums(ctx context.Context, saved []savedHash, done *atomic.Int64) ([]string, []string, error) {
	files := s.Manifest.Files
	sums := make([]string, len(files))
	reread := make([]bool, len(files))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(CompleteConcurrency, runtime.GOMAXPROCS(0)))

	for i, f := range files {
		g.Go(func() error {
			sum, rehashed, err := s.fileSum(gctx, i, saved[i], done)
			if err != nil {
				return errors.Wrapf(err, "hash %s", f.Path)
			}

			sums[i], reread[i] = sum, rehashed

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, nil, err
	}

	var rehashed []string

	for i, r := range reread {
		if r {
			rehashed = append(rehashed, files[i].Path)
		}
	}

	return sums, rehashed, nil
}

// fileSum returns the sha256 of a complete file from saved, reading back only
// what it does not cover. A sum that needed reading is saved, so a retried
// complete does not read it again.
func (s *UploadSession) fileSum(ctx context.Context, index int, saved savedHash, done *atomic.Int64) (string, bool, error) {
	h, at, size := saved.h, saved.at, s.Manifest.Files[index].Size

	if at == size {
		return hex.EncodeToString(h.Sum(nil)), false, nil
	}

	if err := s.hashRange(ctx, index, at, size, h, done); err != nil {
		return "", false, err
	}

	if err := s.saveHashState(index, size, h); err != nil {
		klog.Warningf("upload %s: failed to save the hash of %s: %v", s.Manifest.ID, s.Manifest.Files[index].Path, err)
	}

	return hex.EncodeToString(h.Sum(nil)), true, nil
}

// progressReader stops a read-back when ctx ends and counts what it read.
type progressReader struct {
	ctx  context.Context
	r    io.Reader
	done *atomic.Int64
}

func (p *progressReader) Read(b []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}

	n, err := p.r.Read(b)
	if p.done != nil {
		p.done.Add(int64(n))
	}

	return n, err
}
