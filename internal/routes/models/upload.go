package models

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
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
	uploadOnlyFileText     = "uploads are only available on BentoML registries backed by file:// or nfs://"
	uploadPermissionHint   = "the owner of .staging/ and models/"

	// A second complete or delete of the same session gives up quickly; the
	// first may legitimately run for minutes.
	sessionLockTimeout = time.Second
	// Taking a file's lock interrupts the PATCH holding it, which then has to
	// notice and return.
	fileLockTimeout = 20 * time.Second
)

var errUploadBusy = stderrors.New("this upload session is being completed or deleted")

var uploadErrorStatus = storeErrorStatus{
	{bentoml.ErrInvalidArgument, http.StatusBadRequest, reasonInvalid},
	{bentoml.ErrUploadNotFound, http.StatusNotFound, reasonNotFound},
	{bentoml.ErrUploadIncomplete, http.StatusConflict, reasonUploadIncomplete},
	{bentoml.ErrUploadFileExists, http.StatusConflict, reasonAlreadyExists},
	{errUploadBusy, http.StatusConflict, reasonUploadBusy},
	{bentoml.ErrModelExists, http.StatusConflict, reasonAlreadyExists},
}

func respondUploadError(c *gin.Context, context string, err error) {
	respondStoreError(c, context, err, uploadErrorStatus, uploadPermissionHint)
}

// uploads serves browser uploads: a session per model directory, and a tus
// upload per file inside it. Session state lives on the store, so only the
// locks are in memory.
type uploads struct {
	deps   *Dependencies
	locker *memorylocker.MemoryLocker
	tus    http.Handler
}

func newUploads(deps *Dependencies) *uploads {
	u := &uploads{deps: deps, locker: memorylocker.New()}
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
	respondSession(c, http.StatusCreated, session)
}

func respondSession(c *gin.Context, status int, session *bentoml.UploadSession) {
	files, err := session.Status()
	if err != nil {
		respondUploadError(c, "Failed to read upload session", err)

		return
	}

	complete := true
	for _, f := range files {
		complete = complete && f.Complete
	}

	m := session.Manifest
	c.JSON(status, uploadSessionResponse{
		ID: m.ID, Name: m.Name, Version: m.Version, Force: m.Force, CreatedAt: m.CreatedAt,
		Files: files, Complete: complete,
	})
}

func (u *uploads) status(c *gin.Context) {
	handle, session := openUploadSession(c, u.deps)
	if session == nil {
		return
	}
	defer handle.client.Disconnect() //nolint:errcheck

	respondSession(c, http.StatusOK, session)
}

func (u *uploads) delete(c *gin.Context) {
	handle, session := openUploadSession(c, u.deps)
	if session == nil {
		return
	}
	defer handle.client.Disconnect() //nolint:errcheck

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
	defer handle.client.Disconnect() //nolint:errcheck

	m := session.Manifest
	force := req.Force || m.Force

	if force && refuseIfInUse(c, u.deps, m.Name, m.Version) {
		return
	}

	unlock, err := u.lockSession(c.Request.Context(), session)
	if err != nil {
		respondUploadError(c, "Failed to complete upload", err)

		return
	}
	defer unlock()

	started := time.Now()

	result, err := session.Complete(c.Request.Context(), force)
	if err != nil {
		respondUploadError(c, fmt.Sprintf("Failed to publish upload %s as %s:%s", m.ID, m.Name, m.Version), err)

		return
	}

	if len(result.Rehashed) > 0 {
		klog.Infof("Upload %s: recomputed the checksum of %d file(s) whose streaming hash was lost: %v",
			m.ID, len(result.Rehashed), result.Rehashed)
	}

	klog.Infof("Published upload %s as %s:%s in %s", m.ID, m.Name, m.Version, time.Since(started).Round(time.Millisecond))

	model, err := handle.client.GetModelVersion(m.Name, m.Version)
	if err != nil {
		klog.Warningf("Published %s:%s but could not read it back: %v", m.Name, m.Version, err)

		model = &v1.ModelVersion{Name: m.Version}
	}

	warnings := result.Warnings
	if warnings == nil {
		warnings = []bentoml.Problem{}
	}

	c.JSON(http.StatusCreated, importInboxResponse{Name: m.Name, Version: m.Version, Model: model, Warnings: warnings})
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
