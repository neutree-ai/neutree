package models

import (
	stderrors "errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/model_registry"
	"github.com/neutree-ai/neutree/internal/model_registry/bentoml"
)

const (
	reasonInvalid           = "invalid_argument"
	reasonImportInProgress  = "import_in_progress"
	reasonCheckFailed       = "check_failed"
	reasonPermissionDenied  = "storage_permission_denied"
	inboxOnlyNFSBentoMLText = "the inbox is only available on BentoML registries backed by nfs://"
)

type importInboxRequest struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
	Force   bool   `json:"force,omitempty"`
}

type importInboxResponse struct {
	Name     string            `json:"name"`
	Version  string            `json:"version"`
	Model    *v1.ModelVersion  `json:"model"`
	Warnings []bentoml.Problem `json:"warnings"`
}

// openInbox answers the request itself and returns nil when the registry has
// no usable inbox.
func openInbox(c *gin.Context, deps *Dependencies) (*registryHandle, model_registry.InboxRegistry) {
	handle, inbox, ok := openRegistryAs[model_registry.InboxRegistry](c, deps, "inbox", inboxOnlyNFSBentoMLText)
	if !ok {
		return nil, nil
	}

	return handle, inbox
}

// openRegistryAs connects the request's registry as a T. It answers the
// request itself and returns ok false when that fails or the registry is not a
// T, which is asserted before Connect so such registries are never mounted.
// The caller disconnects the handle.
func openRegistryAs[T any](c *gin.Context, deps *Dependencies, purpose, unsupported string) (*registryHandle, T, bool) {
	var none T

	registry, err := findModelRegistry(c, deps)
	if err != nil {
		klog.Errorf("Failed to get model registry: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"message": err.Error()})

		return nil, none, false
	}

	client, err := model_registry.NewModelRegistry(registry)
	if err != nil {
		klog.Warningf("Failed to create model registry client for %s: %v", purpose, err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"message": err.Error(), "reason": reasonUnavailable})

		return nil, none, false
	}

	store, ok := client.(T)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"message": unsupported, "reason": reasonNotSupported})

		return nil, none, false
	}

	if err := client.Connect(); err != nil {
		klog.Warningf("Failed to connect model registry for %s: %v", purpose, err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"message": err.Error(), "reason": reasonUnavailable})

		return nil, none, false
	}

	return &registryHandle{registry: registry, client: client}, store, true
}

// resolveNameVersion generates a version when none is given and validates
// both. It answers the request itself and returns ok false when that fails.
func resolveNameVersion(c *gin.Context, name, version string) (string, string, bool) {
	if version == "" {
		generated, err := bentoml.GenerateVersion()
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"message": fmt.Sprintf("Failed to generate version: %v", err)})

			return "", "", false
		}

		version = *generated
	}

	name, version, err := bentoml.ValidateNameVersion(name, version)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"message": err.Error(), "reason": reasonInvalid})

		return "", "", false
	}

	return name, version, true
}

func listInbox(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		handle, inbox := openInbox(c, deps)
		if inbox == nil {
			return
		}
		defer handle.client.Disconnect() //nolint:errcheck

		entries, err := inbox.ListInbox(c.Request.Context())
		if err != nil {
			respondInboxError(c, "Failed to list the inbox", err)

			return
		}

		c.JSON(http.StatusOK, entries)
	}
}

func importInbox(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		dir := c.Param("dir")
		if err := bentoml.ValidateInboxDirName(dir); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"message": err.Error(), "reason": reasonInvalid})

			return
		}

		var req importInboxRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"message": "Invalid import request", "reason": reasonInvalid})

			return
		}

		name, version, ok := resolveNameVersion(c, req.Name, req.Version)
		if !ok {
			return
		}

		handle, inbox := openInbox(c, deps)
		if inbox == nil {
			return
		}
		defer handle.client.Disconnect() //nolint:errcheck

		if req.Force && refuseIfInUse(c, deps, name, version) {
			return
		}

		model, warnings, err := inbox.ImportFromInbox(c.Request.Context(), dir, name, version, req.Force)
		if err != nil {
			respondInboxError(c, fmt.Sprintf("Failed to import inbox/%s as %s:%s", dir, name, version), err)

			return
		}

		if warnings == nil {
			warnings = []bentoml.Problem{}
		}

		klog.Infof("Imported inbox/%s as %s:%s", dir, name, version)
		c.JSON(http.StatusCreated, importInboxResponse{Name: name, Version: version, Model: model, Warnings: warnings})
	}
}

// storeErrorStatus maps plain sentinel errors to their status and reason.
type storeErrorStatus []struct {
	target error
	status int
	reason string
}

var inboxErrorStatus = storeErrorStatus{
	{bentoml.ErrInvalidArgument, http.StatusBadRequest, reasonInvalid},
	{bentoml.ErrInboxEntryNotFound, http.StatusNotFound, reasonNotFound},
	{bentoml.ErrImportInProgress, http.StatusConflict, reasonImportInProgress},
	{bentoml.ErrModelExists, http.StatusConflict, reasonAlreadyExists},
}

const inboxPermissionHint = "the owner of inbox/, models/ and the directory"

func respondInboxError(c *gin.Context, context string, err error) {
	respondStoreError(c, context, err, inboxErrorStatus, inboxPermissionHint)
}

// respondStoreError answers a failed write into a file-based store. ownersHint
// names the directories whose owner a permission failure points at.
func respondStoreError(c *gin.Context, context string, err error, table storeErrorStatus, ownersHint string) {
	storeError(context, err, table, ownersHint).write(c)
}

// storeError is respondStoreError's answer without a request to write it to.
func storeError(context string, err error, table storeErrorStatus, ownersHint string) apiError {
	message := fmt.Sprintf("%s: %v", context, err)

	var checkErr *bentoml.CheckFailedError
	if stderrors.As(err, &checkErr) {
		return apiError{
			Status:   http.StatusUnprocessableEntity,
			Message:  message,
			Reason:   reasonCheckFailed,
			Problems: checkErr.Problems,
		}
	}

	for _, e := range table {
		if stderrors.Is(err, e.target) {
			return apiError{Status: e.status, Message: message, Reason: e.reason}
		}
	}

	if bentoml.IsPermission(err) {
		// Usually root_squash on the export: the API server writes as nobody.
		klog.Warning(message)

		return apiError{
			Status: http.StatusInternalServerError,
			Message: fmt.Sprintf("%s: permission denied on the registry's NFS storage; check the NFS export "+
				"options (root_squash / all_squash, anonuid) and %s: %v", context, ownersHint, err),
			Reason: reasonPermissionDenied,
		}
	}

	if e, ok := registryError(context, err); ok {
		return e
	}

	klog.Error(message)

	return apiError{Status: http.StatusInternalServerError, Message: message}
}
