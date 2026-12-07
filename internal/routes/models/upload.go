package models

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tus/tusd/v2/pkg/handler"
	"github.com/tus/tusd/v2/pkg/memorylocker"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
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
	uploadOnlyFileText        = "uploads are only available on BentoML registries backed by file:// or nfs://"
	uploadPermissionHint      = "the owner of .staging/ and models/"

	// A second complete or delete of the same session gives up quickly; the
	// first may legitimately run for minutes.
	sessionLockTimeout = time.Second
	// Taking a file's lock interrupts the PATCH holding it, which then has to
	// notice and return.
	fileLockTimeout = 20 * time.Second
)

var (
	errUploadBusy      = stderrors.New("this upload session is being completed or deleted")
	errUploadCompleted = stderrors.New("this upload session is already published")
	errModelInUse      = stderrors.New("the model version is used by an endpoint and cannot be replaced")
)

var uploadErrorStatus = storeErrorStatus{
	{bentoml.ErrInvalidArgument, http.StatusBadRequest, reasonInvalid},
	{bentoml.ErrUploadNotFound, http.StatusNotFound, reasonNotFound},
	{bentoml.ErrUploadIncomplete, http.StatusConflict, reasonUploadIncomplete},
	{bentoml.ErrUploadFileExists, http.StatusConflict, reasonAlreadyExists},
	{errUploadBusy, http.StatusConflict, reasonUploadBusy},
	{errUploadCompleted, http.StatusConflict, reasonUploadCompleted},
	{errModelInUse, http.StatusConflict, reasonInUse},
	{bentoml.ErrModelExists, http.StatusConflict, reasonAlreadyExists},
}

func respondUploadError(c *gin.Context, context string, err error) {
	respondStoreError(c, context, err, uploadErrorStatus, uploadPermissionHint)
}

// uploads serves browser uploads: a session per model directory, and a tus
// upload per file inside it. Session state lives on the store, so only the
// locks and the set of completes running here are in memory.
type uploads struct {
	deps   *Dependencies
	locker *memorylocker.MemoryLocker
	tus    http.Handler

	// owner names this process in the completion records it writes. A record
	// from the same host but another instance was left by an earlier run of
	// this server, which is gone, so it is not waited out.
	host    string
	owner   string
	running sync.Map
}

func newUploads(deps *Dependencies) *uploads {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}

	u := &uploads{deps: deps, locker: memorylocker.New(), host: host, owner: host + "/" + uuid.NewString()}
	u.tus = newTusHandler(u.locker)

	return u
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
	registry, err := findModelRegistry(c, deps)
	if err != nil {
		klog.Errorf("Failed to get model registry: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"message": err.Error()})

		return nil, ""
	}

	client, err := model_registry.NewModelRegistry(registry)
	if err != nil {
		klog.Warningf("Failed to create model registry client for upload: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"message": err.Error(), "reason": reasonUnavailable})

		return nil, ""
	}

	// Asserted before Connect so registries that cannot take uploads are never mounted.
	store, ok := client.(model_registry.UploadRegistry)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"message": uploadOnlyFileText, "reason": reasonNotSupported})

		return nil, ""
	}

	if err := client.Connect(); err != nil {
		klog.Warningf("Failed to connect model registry for upload: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"message": err.Error(), "reason": reasonUnavailable})

		return nil, ""
	}

	root, err := store.UploadRoot()
	if err != nil {
		client.Disconnect() //nolint:errcheck
		respondUploadError(c, "Model registry storage is not available", err)

		return nil, ""
	}

	return &registryHandle{registry: registry, client: client}, root
}

// openUploadSession also refuses a session created through another registry or
// workspace, which can happen when two registries share one export.
func openUploadSession(c *gin.Context, deps *Dependencies) (*registryHandle, *bentoml.UploadSession) {
	handle, root := openUploadStore(c, deps)
	if handle == nil {
		return nil, nil
	}

	id := c.Param("upload")

	session, err := bentoml.OpenUploadSession(root, id)
	if err == nil && (session.Manifest.Workspace != c.Param("workspace") || session.Manifest.Registry != c.Param("registry")) {
		err = fmt.Errorf("%w: %s", bentoml.ErrUploadNotFound, id)
	}

	if err != nil {
		handle.client.Disconnect() //nolint:errcheck
		respondUploadError(c, "Failed to open upload session", err)

		return nil, nil
	}

	return handle, session
}

func (u *uploads) create(c *gin.Context) {
	var req createUploadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": "Invalid upload request", "reason": reasonInvalid})

		return
	}

	if req.Version == "" {
		generated, err := bentoml.GenerateVersion()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"message": fmt.Sprintf("Failed to generate version: %v", err)})

			return
		}

		req.Version = *generated
	}

	name, version, err := bentoml.ValidateNameVersion(req.Name, req.Version)
	if err == nil {
		err = bentoml.ValidateUploadFiles(req.Files)
	}

	if err != nil {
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
	u.respondSession(c, http.StatusCreated, handle, session)
}

// completion reads the session's last complete as it stands: a record left
// "completing" by a server that is gone is reported as what became of it.
func (u *uploads) completion(session *bentoml.UploadSession) (*bentoml.UploadCompletion, error) {
	rec, err := session.Completion()
	if err != nil || rec == nil || rec.Phase != bentoml.UploadPhaseCompleting || u.completeAlive(session.Manifest.ID, rec) {
		return rec, err
	}

	if rec.Step == bentoml.CompleteStepPublishing && session.Published() {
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

func (u *uploads) completeAlive(id string, rec *bentoml.UploadCompletion) bool {
	if _, ok := u.running.Load(id); ok {
		return true
	}

	if host, _, _ := strings.Cut(rec.Owner, "/"); host == u.host {
		return false
	}

	// Another replica's complete, alive while it keeps its record fresh.
	return time.Since(rec.UpdatedAt) < bentoml.CompleteStaleAfter
}

func (u *uploads) respondSession(c *gin.Context, status int, handle *registryHandle, session *bentoml.UploadSession) {
	rec, err := u.completion(session)
	if err != nil {
		respondUploadError(c, "Failed to read upload session", err)

		return
	}

	m := session.Manifest
	resp := uploadSessionResponse{
		ID: m.ID, Name: m.Name, Version: m.Version, Force: m.Force, CreatedAt: m.CreatedAt,
		Phase: bentoml.UploadPhaseUploading,
	}

	if rec != nil {
		resp.Phase, resp.Error = rec.Phase, rec.Failure
		resp.Completion = &uploadCompletionResponse{
			Step: rec.Step, Force: rec.Force, StartedAt: rec.StartedAt, UpdatedAt: rec.UpdatedAt, FinishedAt: rec.FinishedAt,
			HashBytes: rec.HashBytes, HashedBytes: rec.HashedBytes, Rehashed: rec.Rehashed,
		}
	}

	if resp.Phase == bentoml.UploadPhaseCompleted {
		// The files have moved into the model; they all arrived in full.
		for i, f := range m.Files {
			resp.Files = append(resp.Files, bentoml.UploadFileStatus{
				Index: i, Path: f.Path, Size: f.Size, Created: true, Offset: f.Size, Complete: true,
			})
		}

		resp.Complete = true
		resp.Result = publishedModel(handle, m, rec.Warnings)
		c.JSON(status, resp)

		return
	}

	if resp.Files, err = session.Status(); err != nil {
		respondUploadError(c, "Failed to read upload session", err)

		return
	}

	resp.Complete = true
	for _, f := range resp.Files {
		resp.Complete = resp.Complete && f.Complete
	}

	c.JSON(status, resp)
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

func (u *uploads) status(c *gin.Context) {
	handle, session := openUploadSession(c, u.deps)
	if session == nil {
		return
	}
	defer handle.client.Disconnect() //nolint:errcheck

	u.respondSession(c, http.StatusOK, handle, session)
}

func (u *uploads) delete(c *gin.Context) {
	handle, session := openUploadSession(c, u.deps)
	if session == nil {
		return
	}
	defer handle.client.Disconnect() //nolint:errcheck

	// Another replica's complete holds no lock here, only its record.
	if rec, err := u.completion(session); err == nil && rec != nil && rec.Phase == bentoml.UploadPhaseCompleting {
		respondUploadError(c, "Failed to delete upload session", errUploadBusy)

		return
	}

	unlock, err := u.lockSession(c.Request.Context(), session)
	if err != nil {
		respondUploadError(c, "Failed to delete upload session", err)

		return
	}
	defer unlock()

	if err := session.Delete(); err != nil {
		respondUploadError(c, "Failed to delete upload session", err)

		return
	}

	klog.Infof("Deleted upload %s of %s:%s", session.Manifest.ID, session.Manifest.Name, session.Manifest.Version)
	c.Status(http.StatusNoContent)
	c.Writer.WriteHeaderNow()
}

// complete checks what it can at once and answers 202; the rest (reading back
// lost hashes, the structure check, checksums, publishing) can take many
// minutes for a large model and runs in the background, reported by status.
// Asking again while it runs, or after it published, answers with the status.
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

	if u.answerIfStarted(c, handle, session) {
		return
	}

	m := session.Manifest
	force := req.Force || m.Force

	if force && refuseIfInUse(c, u.deps, m.Name, m.Version) {
		return
	}

	unlock, err := u.lockSession(c.Request.Context(), session)
	if err != nil {
		// Lost a race with another complete of the same session.
		if stderrors.Is(err, errUploadBusy) && u.answerIfStarted(c, handle, session) {
			return
		}

		respondUploadError(c, "Failed to complete upload", err)

		return
	}

	// Marked running before the record exists, so no status read in between
	// takes the new record for an abandoned one.
	u.running.Store(m.ID, struct{}{})

	completion, err := session.BeginComplete(u.owner, force)
	if err != nil {
		u.running.Delete(m.ID)
		unlock()
		respondUploadError(c, fmt.Sprintf("Failed to complete upload %s as %s:%s", m.ID, m.Name, m.Version), err)

		return
	}

	u.respondSession(c, http.StatusAccepted, handle, session)

	// The background run keeps the session's locks and, on NFS, the mount
	// lease this request took, until it is done.
	handedOff = true

	go u.runComplete(handle, session, completion, unlock, force, c.Param("workspace"), c.Param("registry"))
}

// answerIfStarted answers a complete of a session that is already completing
// (202) or published (200) with its status.
func (u *uploads) answerIfStarted(c *gin.Context, handle *registryHandle, session *bentoml.UploadSession) bool {
	rec, err := u.completion(session)
	if err != nil {
		respondUploadError(c, "Failed to read upload session", err)

		return true
	}

	switch {
	case rec == nil:
		return false
	case rec.Phase == bentoml.UploadPhaseCompleting:
		u.respondSession(c, http.StatusAccepted, handle, session)
	case rec.Phase == bentoml.UploadPhaseCompleted:
		u.respondSession(c, http.StatusOK, handle, session)
	default:
		return false
	}

	return true
}

func (u *uploads) runComplete(handle *registryHandle, session *bentoml.UploadSession, completion *bentoml.Completion,
	unlock func(), force bool, workspace, registry string) {
	m := session.Manifest
	what := fmt.Sprintf("Failed to publish upload %s as %s:%s", m.ID, m.Name, m.Version)

	defer handle.client.Disconnect() //nolint:errcheck
	defer unlock()
	defer u.running.Delete(m.ID)

	defer func() {
		if r := recover(); r != nil {
			klog.Errorf("%s: panic: %v", what, r)
			completion.Fail(bentoml.UploadFailure{Reason: reasonCompleteFailed, Message: what + ": internal error"})
		}
	}()

	// The version may have been deployed while the files were being hashed.
	beforePublish := func() error {
		if !force {
			return nil
		}

		references, err := endpointReferences(u.deps, workspace, registry, m.Name, m.Version)
		if err != nil {
			return fmt.Errorf("check model references: %w", err)
		}

		if len(references) > 0 {
			return fmt.Errorf("%w: %s", errModelInUse, referenceHint(references))
		}

		return nil
	}

	started := time.Now()

	result, err := completion.Run(context.Background(), beforePublish)
	if err != nil {
		_, body := storeError(what, err, uploadErrorStatus, uploadPermissionHint)
		completion.Fail(failureOf(body))
		klog.Warningf("%s: %v", what, err)

		return
	}

	if len(result.Rehashed) > 0 {
		klog.Infof("Upload %s: recomputed the checksum of %d file(s) whose streaming hash was lost: %v",
			m.ID, len(result.Rehashed), result.Rehashed)
	}

	klog.Infof("Published upload %s as %s:%s in %s", m.ID, m.Name, m.Version, time.Since(started).Round(time.Millisecond))
}

// failureOf turns an error response body into the failure a status reports.
func failureOf(body gin.H) bentoml.UploadFailure {
	f := bentoml.UploadFailure{Reason: reasonCompleteFailed}

	if message, ok := body["message"].(string); ok {
		f.Message = message
	}

	if reason, ok := body["reason"].(string); ok {
		f.Reason = reason
	}

	if problems, ok := body["problems"].([]bentoml.Problem); ok {
		f.Problems = problems
	}

	return f
}

// lockSession keeps uploads, complete and delete of one session apart. Taking
// each file's lock interrupts a PATCH still writing it; complete has already
// found every file in full by then, and delete wants it stopped.
func (u *uploads) lockSession(ctx context.Context, session *bentoml.UploadSession) (func(), error) {
	var held []handler.Lock

	unlock := func() {
		for i := len(held) - 1; i >= 0; i-- {
			if err := held[i].Unlock(); err != nil {
				klog.Warningf("upload %s: failed to release a lock: %v", session.Manifest.ID, err)
			}
		}
	}

	take := func(id string, timeout time.Duration) error {
		lock, err := u.locker.NewLock(id)
		if err != nil {
			return err
		}

		lockCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		if err := lock.Lock(lockCtx, func() {}); err != nil {
			return err
		}

		held = append(held, lock)

		return nil
	}

	if err := take(session.Manifest.ID, sessionLockTimeout); err != nil {
		return nil, fmt.Errorf("%w: %v", errUploadBusy, err)
	}

	for i := range session.Manifest.Files {
		if err := take(tusUploadID(session.Manifest.ID, i), fileLockTimeout); err != nil {
			unlock()

			return nil, fmt.Errorf("%w: file %s is still being written: %v", errUploadBusy, session.Manifest.Files[i].Path, err)
		}
	}

	return unlock, nil
}
