package models

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tus/tusd/v2/pkg/handler"
	"golang.org/x/sync/errgroup"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/lease"
	"github.com/neutree-ai/neutree/internal/lifecycle"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
)

const (
	reasonUploadIncomplete = "upload_incomplete"
	reasonUploadBusy       = "upload_busy"
	reasonUploadCompleted  = "upload_completed"
	// reasonCompleteInterrupted — the server running a complete went away; the
	// session can be completed again.
	reasonCompleteInterrupted = "complete_interrupted"
	reasonCompleteFailed      = "complete_failed"
	// reasonStorageSlow — the registry's storage did not answer a status read in
	// time; the read goes on and a later poll gets its answer.
	reasonStorageSlow = "storage_slow"
	// reasonTooManyUploads — this process already serves as many file
	// transfers as it takes; the client tries again after Retry-After.
	reasonTooManyUploads = "too_many_uploads"
	uploadOnlyFileText   = "uploads are only available on BentoML registries backed by file:// or nfs://"
	uploadPermissionHint = "the owner of .staging/ and models/"
)

var (
	errUploadBusy      = stderrors.New("this upload session is being completed or deleted")
	errUploadCompleted = stderrors.New("this upload session is already published")
	errModelInUse      = stderrors.New("the model version is used by an endpoint and cannot be replaced")
	errCompleteLost    = stderrors.New("this server lost its hold on the upload session; complete the upload again")
	errServerStopping  = stderrors.New("this server is shutting down; try again")
	errCompleteStopped = stderrors.New("the server running the complete shut down; complete the upload again")
	errStorageSlow     = stderrors.New("the model registry storage is slow to answer; try again")
)

// DefaultUploadStreams matches the browser's three files at a time, so one
// tab gets a replica's full rate.
const DefaultUploadStreams = 3

// uploadStreamsRetryAfter is short next to a 256 MiB PATCH, so a freed slot is
// not left idle long.
const uploadStreamsRetryAfter = 5 * time.Second

// statusReadTimeout is far above a healthy NFS read (milliseconds) and well
// below the 60-second timeouts of the proxies in front of the API.
const statusReadTimeout = 5 * time.Second

var uploadErrorStatus = storeErrorStatus{
	{bentoml.ErrInvalidArgument, http.StatusBadRequest, reasonInvalid},
	{bentoml.ErrUploadNotFound, http.StatusNotFound, reasonNotFound},
	{bentoml.ErrUploadIncomplete, http.StatusConflict, reasonUploadIncomplete},
	{bentoml.ErrUploadFileExists, http.StatusConflict, reasonAlreadyExists},
	{errUploadBusy, http.StatusConflict, reasonUploadBusy},
	{errUploadCompleted, http.StatusConflict, reasonUploadCompleted},
	{errModelInUse, http.StatusConflict, reasonInUse},
	{errCompleteLost, http.StatusConflict, reasonCompleteInterrupted},
	{errCompleteStopped, http.StatusConflict, reasonCompleteInterrupted},
	{errServerStopping, http.StatusServiceUnavailable, reasonUnavailable},
	{errStorageSlow, http.StatusServiceUnavailable, reasonStorageSlow},
	{bentoml.ErrModelExists, http.StatusConflict, reasonAlreadyExists},
}

func respondUploadError(c *gin.Context, context string, err error) {
	respondStoreError(c, context, err, uploadErrorStatus, uploadPermissionHint)
}

// uploads serves browser uploads: a session per model directory, and a tus
// upload per file inside it. Session state lives on the store and locks are
// leases shared by the replicas, so only the set of completes running here is
// in memory.
type uploads struct {
	deps   *Dependencies
	locker *leaseLocker
	tus    http.Handler

	// owner names this process in the completion records and leases it writes.
	owner   string
	running sync.Map
	// stopper ends PATCHes, lock waits and completes when the server stops.
	stopper *lifecycle.Stopper

	// streams holds a token per PATCH being served; sha256 runs inline on each
	// stream, so this bounds the cores uploads take.
	streams chan struct{}

	statusTimeout time.Duration
	// readStatus is sessionView; tests swap it to hold a read.
	readStatus func(*registryHandle, *bentoml.UploadSession) (*uploadSessionResponse, error)
	readsMu    sync.Mutex
	reads      map[string]*statusRead
}

func newUploads(deps *Dependencies) *uploads {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}

	owner := host + "/" + uuid.NewString()

	stopper := deps.Stopper
	if stopper == nil {
		stopper = lifecycle.NewStopper()
	}

	streams := deps.UploadStreams
	if streams <= 0 {
		streams = DefaultUploadStreams
	}

	u := &uploads{
		deps: deps, locker: newLeaseLocker(deps.Leases, owner), owner: owner, stopper: stopper,
		streams:       make(chan struct{}, streams),
		statusTimeout: statusReadTimeout, reads: map[string]*statusRead{},
	}
	u.readStatus = u.sessionView

	u.tus = newTusHandler(u.locker, u.admitFile)

	return u
}

// stoppable is parent, also cancelled with cause when the server starts to
// stop, so a long wait or transfer ends and lets go of its leases before exit.
func (u *uploads) stoppable(parent context.Context, cause error) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(u.stopper.Context(), func() { cancel(cause) })

	return ctx, func() {
		stop()
		cancel(nil)
	}
}

func (u *uploads) stopping() bool {
	return u.stopper.Context().Err() != nil
}

func (u *uploads) register(group *gin.RouterGroup) {
	group.POST("", u.create)
	group.GET("/:upload", u.status)
	group.DELETE("/:upload", u.delete)
	group.POST("/:upload/complete", u.complete)
	group.POST("/:upload/files", u.serveTus)
	group.HEAD("/:upload/files/:file", u.serveTus)
	group.PATCH("/:upload/files/:file", u.serveTus)
}

type createUploadRequest struct {
	Name    string               `json:"name"`
	Version string               `json:"version,omitempty"`
	Force   bool                 `json:"force,omitempty"`
	Files   []bentoml.UploadFile `json:"files"`
}

type uploadSessionResponse struct {
	ID        string                     `json:"id"`
	Name      string                     `json:"name"`
	Version   string                     `json:"version"`
	Force     bool                       `json:"force"`
	CreatedAt time.Time                  `json:"created_at"`
	Files     []bentoml.UploadFileStatus `json:"files"`
	// Complete says every file is in full, so the session can be completed.
	Complete bool `json:"complete"`
	// Phase is uploading until complete is asked for, then completing, and at
	// last completed or failed. A failed session can be completed again.
	Phase      bentoml.UploadPhase       `json:"phase"`
	Completion *uploadCompletionResponse `json:"completion,omitempty"`
	// Error is why the last complete failed, shaped as an error response.
	Error *bentoml.UploadFailure `json:"error,omitempty"`
	// Result is the published model, shaped as an inbox import's answer.
	Result *importInboxResponse `json:"result,omitempty"`
}

type uploadCompletionResponse struct {
	Step       bentoml.CompleteStep `json:"step,omitempty"`
	Force      bool                 `json:"force"`
	StartedAt  time.Time            `json:"started_at"`
	UpdatedAt  time.Time            `json:"updated_at"`
	FinishedAt *time.Time           `json:"finished_at,omitempty"`
	// HashBytes is how much has to be read back to recompute lost checksums,
	// HashedBytes how much of it has been.
	HashBytes   int64    `json:"hash_bytes"`
	HashedBytes int64    `json:"hashed_bytes"`
	Rehashed    []string `json:"rehashed,omitempty"`
}

type completeUploadRequest struct {
	// Force replaces an existing version even if the session was created without it.
	Force bool `json:"force,omitempty"`
}

// openUploadStore answers the request itself and returns a nil handle when the
// registry cannot take uploads. The caller disconnects the handle, which on NFS
// releases the mount lease held for this request.
func openUploadStore(c *gin.Context, deps *Dependencies) (*registryHandle, string) {
	handle, store, ok := openRegistryAs[model_registry.UploadRegistry](c, deps, "upload", uploadOnlyFileText)
	if !ok {
		return nil, ""
	}

	root, err := store.UploadRoot()
	if err != nil {
		handle.client.Disconnect() //nolint:errcheck
		respondUploadError(c, "Model registry storage is not available", err)

		return nil, ""
	}

	return handle, root
}

// openUploadSession also refuses a session created through another registry or
// workspace, which can happen when two registries share one export.
func openUploadSession(c *gin.Context, deps *Dependencies) (*registryHandle, *bentoml.UploadSession) {
	handle, root := openUploadStore(c, deps)
	if handle == nil {
		return nil, nil
	}

	session, err := findUploadSession(root, c.Param("workspace"), c.Param("registry"), c.Param("upload"))
	if err != nil {
		handle.client.Disconnect() //nolint:errcheck
		respondUploadError(c, "Failed to open upload session", err)

		return nil, nil
	}

	return handle, session
}

func findUploadSession(root, workspace, registry, id string) (*bentoml.UploadSession, error) {
	session, err := bentoml.OpenUploadSession(root, id)
	if err == nil && (session.Manifest.Workspace != workspace || session.Manifest.Registry != registry) {
		err = fmt.Errorf("%w: %s", bentoml.ErrUploadNotFound, id)
	}

	return session, err
}

func (u *uploads) create(c *gin.Context) {
	var req createUploadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": "Invalid upload request", "reason": reasonInvalid})

		return
	}

	name, version, ok := resolveNameVersion(c, req.Name, req.Version)
	if !ok {
		return
	}

	if err := bentoml.ValidateUploadFiles(req.Files); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error(), "reason": reasonInvalid})

		return
	}

	handle, root := openUploadStore(c, u.deps)
	if handle == nil {
		return
	}
	defer handle.client.Disconnect() //nolint:errcheck

	// Checked again at complete; refusing here saves uploading a model that
	// could never replace the version.
	if req.Force && refuseIfInUse(c, u.deps, name, version) {
		return
	}

	session, err := bentoml.CreateUploadSession(root, bentoml.UploadManifest{
		Workspace: c.Param("workspace"),
		Registry:  c.Param("registry"),
		Name:      name,
		Version:   version,
		Force:     req.Force,
		Files:     req.Files,
	})
	if err != nil {
		respondUploadError(c, fmt.Sprintf("Failed to start uploading %s:%s", name, version), err)

		return
	}

	klog.Infof("Started upload %s of %s:%s (%d files)", session.Manifest.ID, name, version, len(req.Files))

	// A new session has no complete and no file created yet.
	resp := newSessionResponse(session.Manifest)
	resp.Files = fileStatuses(session.Manifest, false)
	c.JSON(http.StatusCreated, resp)
}

// completion reads the session's last complete as it stands: a record left
// "completing" by a server that is gone is reported as what became of it.
func (u *uploads) completion(session *bentoml.UploadSession) (*bentoml.UploadCompletion, error) {
	rec, err := session.Completion()
	if err != nil || rec == nil || rec.Phase != bentoml.UploadPhaseCompleting || u.completeAlive(session.Manifest.ID) {
		return rec, err
	}

	// The complete may have finished and let go between the two reads.
	if rec, err = session.Completion(); err != nil || rec == nil || rec.Phase != bentoml.UploadPhaseCompleting {
		return rec, err
	}

	if session.IsPublished(rec) {
		rec.Phase = bentoml.UploadPhaseCompleted

		return rec, nil
	}

	rec.Phase = bentoml.UploadPhaseFailed
	rec.Failure = &bentoml.UploadFailure{
		Reason:  reasonCompleteInterrupted,
		Message: "the complete stopped because the server running it went away; complete the upload again",
	}

	return rec, nil
}

// completeAlive reports whether some replica still runs the session's
// complete, which holds the session's lease until it has recorded its end.
func (u *uploads) completeAlive(id string) bool {
	if _, ok := u.running.Load(id); ok {
		return true
	}

	return u.locker.held(id)
}

func (u *uploads) respondSession(c *gin.Context, status int, handle *registryHandle, session *bentoml.UploadSession) {
	resp, err := u.sessionView(handle, session)
	if err != nil {
		respondUploadError(c, "Failed to read upload session", err)

		return
	}

	c.JSON(status, resp)
}

func (u *uploads) sessionView(handle *registryHandle, session *bentoml.UploadSession) (*uploadSessionResponse, error) {
	rec, err := u.completion(session)
	if err != nil {
		return nil, err
	}

	m := session.Manifest
	resp := newSessionResponse(m)

	if rec != nil {
		resp.Phase, resp.Error = rec.Phase, rec.Failure
		resp.Completion = &uploadCompletionResponse{
			Step: rec.Step, Force: rec.Force, StartedAt: rec.StartedAt, UpdatedAt: rec.UpdatedAt, FinishedAt: rec.FinishedAt,
			HashBytes: rec.HashBytes, HashedBytes: rec.HashedBytes, Rehashed: rec.Rehashed,
		}
	}

	switch resp.Phase {
	case bentoml.UploadPhaseCompleting, bentoml.UploadPhaseCompleted:
		// A complete only starts once every file is in full.
		resp.Files, resp.Complete = fileStatuses(m, true), true

		if resp.Phase == bentoml.UploadPhaseCompleted {
			resp.Result = publishedModel(handle, m, rec.Warnings)
		}

		return resp, nil
	}

	if resp.Files, err = session.Status(); err != nil {
		return nil, err
	}

	resp.Complete = true
	for _, f := range resp.Files {
		resp.Complete = resp.Complete && f.Complete
	}

	return resp, nil
}

func newSessionResponse(m bentoml.UploadManifest) *uploadSessionResponse {
	return &uploadSessionResponse{
		ID: m.ID, Name: m.Name, Version: m.Version, Force: m.Force, CreatedAt: m.CreatedAt,
		Phase: bentoml.UploadPhaseUploading,
	}
}

// fileStatuses reports every file of m as uploaded in full, or as not created.
func fileStatuses(m bentoml.UploadManifest, full bool) []bentoml.UploadFileStatus {
	out := make([]bentoml.UploadFileStatus, len(m.Files))

	for i, f := range m.Files {
		out[i] = bentoml.UploadFileStatus{Index: i, Path: f.Path, Size: f.Size}
		if full {
			out[i].Created, out[i].Offset, out[i].Complete = true, f.Size, true
		}
	}

	return out
}

func publishedModel(handle *registryHandle, m bentoml.UploadManifest, warnings []bentoml.Problem) *importInboxResponse {
	model, err := handle.client.GetModelVersion(m.Name, m.Version)
	if err != nil {
		klog.V(2).Infof("Upload %s published %s:%s but it cannot be read now: %v", m.ID, m.Name, m.Version, err)

		model = &v1.ModelVersion{Name: m.Version}
	}

	if warnings == nil {
		warnings = []bentoml.Problem{}
	}

	return &importInboxResponse{Name: m.Name, Version: m.Version, Model: model, Warnings: warnings}
}

// statusRead is one read of a session's status, shared by the polls that
// arrive while it runs.
type statusRead struct {
	done chan struct{}
	resp *uploadSessionResponse
	what string
	err  error
}

// startRead runs read unless a read of key is already running, which it
// returns instead. The read owns handle, so the mount stays held until it
// returns.
func (u *uploads) startRead(key string, handle *registryHandle,
	read func() (string, *uploadSessionResponse, error)) *statusRead {
	u.readsMu.Lock()
	defer u.readsMu.Unlock()

	if running := u.reads[key]; running != nil {
		handle.client.Disconnect() //nolint:errcheck

		return running
	}

	r := &statusRead{done: make(chan struct{})}
	u.reads[key] = r

	go func() {
		defer handle.client.Disconnect() //nolint:errcheck

		r.what, r.resp, r.err = read()

		u.readsMu.Lock()
		delete(u.reads, key)
		u.readsMu.Unlock()
		close(r.done)
	}()

	return r
}

// status answers within statusTimeout. After a replica dies mid-complete, NFS
// can hold reads of the session until the server's lease time runs out; such a
// read cannot be cancelled, so it runs on and later polls join it.
func (u *uploads) status(c *gin.Context) {
	workspace, registry, id := c.Param("workspace"), c.Param("registry"), c.Param("upload")
	key := workspace + "/" + registry + "/" + id

	u.readsMu.Lock()
	read := u.reads[key]
	u.readsMu.Unlock()

	if read == nil {
		handle, root := openUploadStore(c, u.deps)
		if handle == nil {
			return
		}

		read = u.startRead(key, handle, func() (string, *uploadSessionResponse, error) {
			session, err := findUploadSession(root, workspace, registry, id)
			if err != nil {
				return "Failed to open upload session", nil, err
			}

			resp, err := u.readStatus(handle, session)

			return "Failed to read upload session", resp, err
		})
	}

	timer := time.NewTimer(u.statusTimeout)
	defer timer.Stop()

	select {
	case <-read.done:
		if read.err != nil {
			respondUploadError(c, read.what, read.err)

			return
		}

		c.JSON(http.StatusOK, read.resp)
	case <-timer.C:
		klog.Warningf("upload %s: status read still waiting on storage after %s", id, u.statusTimeout)
		c.Header("Retry-After", strconv.Itoa(int(max(time.Second, u.statusTimeout).Seconds())))
		respondUploadError(c, "Failed to read upload session", errStorageSlow)
	case <-c.Request.Context().Done():
	}
}

func (u *uploads) delete(c *gin.Context) {
	handle, session := openUploadSession(c, u.deps)
	if session == nil {
		return
	}
	defer handle.client.Disconnect() //nolint:errcheck

	// Answered as busy rather than as a lock timeout. A complete on another
	// replica is waited for: if it is dead, its leases are taken over.
	if _, ok := u.running.Load(session.Manifest.ID); ok {
		respondUploadError(c, "Failed to delete upload session", errUploadBusy)

		return
	}

	ctx, cancel := u.stoppable(c.Request.Context(), errServerStopping)
	defer cancel()

	lock, err := u.lockSession(ctx, session)
	if err != nil {
		if u.stopping() {
			err = errServerStopping
		}

		respondUploadError(c, "Failed to delete upload session", err)

		return
	}
	defer lock.Unlock()

	if err := session.Delete(); err != nil {
		respondUploadError(c, "Failed to delete upload session", err)

		return
	}

	klog.Infof("Deleted upload %s of %s:%s", session.Manifest.ID, session.Manifest.Name, session.Manifest.Version)
	c.Status(http.StatusNoContent)
	c.Writer.WriteHeaderNow()
}

// complete answers 202 after the quick checks; the rest can take many minutes
// for a large model, so it runs in the background and status reports it.
func (u *uploads) complete(c *gin.Context) {
	var req completeUploadRequest
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"message": "Invalid complete request", "reason": reasonInvalid})

			return
		}
	}

	handle, session := openUploadSession(c, u.deps)
	if session == nil {
		return
	}

	handedOff := false

	defer func() {
		if !handedOff {
			handle.client.Disconnect() //nolint:errcheck
		}
	}()

	if u.answerIfStarted(c, handle, session, false) {
		return
	}

	m := session.Manifest
	force := req.Force || m.Force

	if force && refuseIfInUse(c, u.deps, m.Name, m.Version) {
		return
	}

	// Registered before the wait, so a shutdown either refuses the complete or
	// waits for it to record its end and let go of its leases.
	done, ok := u.stopper.Add()
	if !ok {
		respondUploadError(c, "Failed to complete upload", errServerStopping)

		return
	}

	defer func() {
		if !handedOff {
			done()
		}
	}()

	// A complete that another replica runs holds the leases, and the wait ends
	// in busy. One whose replica went away is taken over within the wait, so a
	// retry after a crash succeeds in one call.
	ctx, cancel := u.stoppable(c.Request.Context(), errServerStopping)
	lock, err := u.lockSession(ctx, session)

	cancel()

	if err != nil {
		if u.stopping() {
			err = errServerStopping
		} else if stderrors.Is(err, errUploadBusy) && u.answerIfStarted(c, handle, session, true) {
			return
		}

		respondUploadError(c, "Failed to complete upload", err)

		return
	}

	// The complete waited for may have published before it went away.
	if rec, err := session.Completion(); err == nil && session.IsPublished(rec) {
		// Released first, so the status does not take this hold for a running complete.
		lock.Unlock()
		u.respondSession(c, http.StatusOK, handle, session)

		return
	}

	// Marked running before the record exists, so no status read in between
	// takes the new record for an abandoned one.
	u.running.Store(m.ID, struct{}{})

	completion, err := session.BeginComplete(u.owner, force)
	if err != nil {
		u.running.Delete(m.ID)
		lock.Unlock()
		respondUploadError(c, fmt.Sprintf("Failed to complete upload %s as %s:%s", m.ID, m.Name, m.Version), err)

		return
	}

	u.respondSession(c, http.StatusAccepted, handle, session)

	// The background run keeps the session's lock and, on NFS, the mount
	// lease this request took, until it is done.
	handedOff = true

	go u.runComplete(handle, session, completion, lock, done)
}

// answerIfStarted answers a complete of a session that is already published
// (200), or completing (202) here or, when remote is set, on another replica.
func (u *uploads) answerIfStarted(c *gin.Context, handle *registryHandle, session *bentoml.UploadSession, remote bool) bool {
	rec, err := u.completion(session)
	if err != nil {
		respondUploadError(c, "Failed to read upload session", err)

		return true
	}

	switch {
	case rec == nil:
		return false
	case rec.Phase == bentoml.UploadPhaseCompleting:
		if _, here := u.running.Load(session.Manifest.ID); !here && !remote {
			return false
		}

		u.respondSession(c, http.StatusAccepted, handle, session)
	case rec.Phase == bentoml.UploadPhaseCompleted:
		u.respondSession(c, http.StatusOK, handle, session)
	default:
		return false
	}

	return true
}

func (u *uploads) runComplete(handle *registryHandle, session *bentoml.UploadSession, completion *bentoml.Completion,
	lock *sessionLock, done func()) {
	m := session.Manifest
	what := fmt.Sprintf("Failed to publish upload %s as %s:%s", m.ID, m.Name, m.Version)

	// Last, so a shutdown waits until the leases are released.
	defer done()
	defer handle.client.Disconnect() //nolint:errcheck
	defer lock.Unlock()
	defer u.running.Delete(m.ID)

	// The record now says completing, and every file write checks that after
	// taking its file's lock, so the session's lease alone keeps the files
	// still; holding a lease per file for the whole run would cost a lease
	// write every few seconds per file.
	lock.releaseFiles()

	defer func() {
		if r := recover(); r != nil {
			klog.Errorf("%s: panic: %v", what, r)
			completion.Fail(bentoml.UploadFailure{Reason: reasonCompleteFailed, Message: what + ": internal error"})
		}
	}()

	// The version may have been deployed while the files were being hashed.
	beforePublish := func() error {
		if !completion.Force() {
			return nil
		}

		return checkNotInUse(u.deps, m.Workspace, m.Registry, m.Name, m.Version)
	}

	started := time.Now()

	// A lost lease stops the run, since another replica may then take the
	// session; release requests are ignored.
	ctx, cancel := u.stoppable(lock.Context(), errServerStopping)
	defer cancel()

	result, err := completion.Run(ctx, beforePublish)
	if err != nil {
		if ctx.Err() != nil {
			if cause := context.Cause(ctx); stderrors.Is(cause, errServerStopping) {
				err = errCompleteStopped
			} else {
				err = fmt.Errorf("%w: %v", errCompleteLost, cause)
			}
		}

		e := storeError(what, err, uploadErrorStatus, uploadPermissionHint)

		failure := bentoml.UploadFailure{Reason: e.Reason, Message: e.Message, Problems: e.Problems}
		if failure.Reason == "" {
			failure.Reason = reasonCompleteFailed
		}

		// Another replica may have taken the session; an orphaned completing
		// record is reported as interrupted anyway.
		if !stderrors.Is(err, errCompleteLost) {
			completion.Fail(failure)
		}

		klog.Warningf("%s: %v", what, err)

		return
	}

	if len(result.Rehashed) > 0 {
		klog.Infof("Upload %s: recomputed the checksum of %d file(s) whose streaming hash was lost: %v",
			m.ID, len(result.Rehashed), result.Rehashed)
	}

	klog.Infof("Published upload %s as %s:%s in %s", m.ID, m.Name, m.Version, time.Since(started).Round(time.Millisecond))
}

// sessionLock holds a session's lease and its files' leases, the session's
// first.
type sessionLock struct {
	id     string
	held   []*leaseLock
	stops  []func() bool
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// Context is cancelled, with the cause, when any of the leases still held is
// lost.
func (l *sessionLock) Context() context.Context {
	return l.ctx
}

func (l *sessionLock) add(lock *leaseLock) {
	l.held = append(l.held, lock)

	leaseCtx := lock.Context()
	l.stops = append(l.stops, context.AfterFunc(leaseCtx, func() {
		if cause := context.Cause(leaseCtx); stderrors.Is(cause, lease.ErrLost) {
			l.cancel(cause)
		}
	}))
}

func (l *sessionLock) Unlock() {
	l.release(0)
	l.cancel(lease.ErrReleased)
}

// releaseFiles lets go of the files' leases and keeps the session's.
func (l *sessionLock) releaseFiles() {
	l.release(1)
}

// release lets go of the leases from index from on.
func (l *sessionLock) release(from int) {
	if from >= len(l.held) {
		return
	}

	for _, stop := range l.stops[from:] {
		stop()
	}

	held := l.held[from:]
	l.held, l.stops = l.held[:from], l.stops[:from]

	g := new(errgroup.Group)
	g.SetLimit(lockSessionConcurrency)

	for _, h := range held {
		g.Go(func() error {
			if err := h.Unlock(); err != nil {
				klog.Warningf("upload %s: failed to release a lock: %v", l.id, err)
			}

			return nil
		})
	}

	_ = g.Wait()
}

// lockSessionConcurrency bounds the locks one session takes or releases at
// once: on Kubernetes they share one rate-limited client.
const lockSessionConcurrency = 16

// lockBusyError says which lock a wait gave up on. It is errUploadBusy to the
// error table, but names no holder: a slow PATCH, a running complete and one
// whose replica is gone all look the same from here.
type lockBusyError struct {
	what string
	err  error
}

func (e *lockBusyError) Error() string {
	return fmt.Sprintf("another request still holds %s; try again (%v)", e.what, e.err)
}

func (e *lockBusyError) Unwrap() []error { return []error{errUploadBusy, e.err} }

// lockSession keeps uploads, complete and delete of one session apart. The
// locks share one deadline, so a dead complete's leases are taken over in one
// TTL rather than one after another.
func (u *uploads) lockSession(ctx context.Context, session *bentoml.UploadSession) (*sessionLock, error) {
	m := session.Manifest
	ids := make([]string, 0, 1+len(m.Files))
	ids = append(ids, m.ID)

	for i := range m.Files {
		ids = append(ids, tusUploadID(m.ID, i))
	}

	batches := (len(ids) + lockSessionConcurrency - 1) / lockSessionConcurrency

	waitCtx, cancelWait := context.WithTimeout(ctx, time.Duration(batches)*u.locker.lockTimeout())
	defer cancelWait()

	held := make([]*leaseLock, len(ids))

	g, gctx := errgroup.WithContext(waitCtx)
	g.SetLimit(lockSessionConcurrency)

	for i, id := range ids {
		g.Go(func() error {
			l := u.locker.newLock(id)
			if err := l.Lock(gctx, func() {}); err != nil {
				what := "this upload session"
				if i > 0 {
					what = "file " + m.Files[i-1].Path
				}

				if stderrors.Is(err, handler.ErrLockTimeout) || stderrors.Is(err, context.Canceled) {
					return &lockBusyError{what: what, err: err}
				}

				return fmt.Errorf("lock %s: %w", what, err)
			}

			held[i] = l

			return nil
		})
	}

	err := g.Wait()

	lockCtx, cancel := context.WithCancelCause(context.Background())
	lock := &sessionLock{id: m.ID, ctx: lockCtx, cancel: cancel}

	for _, l := range held {
		if l != nil {
			lock.add(l)
		}
	}

	if err != nil {
		lock.Unlock()

		return nil, err
	}

	return lock, nil
}
