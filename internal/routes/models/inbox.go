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
	registry, err := findModelRegistry(c, deps)
	if err != nil {
		klog.Errorf("Failed to get model registry: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"message": err.Error()})

		return nil, nil
	}

	client, err := model_registry.NewModelRegistry(registry)
	if err != nil {
		klog.Warningf("Failed to create model registry client for inbox: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"message": err.Error(), "reason": reasonUnavailable})

		return nil, nil
	}

	// Asserted before Connect so registries without an inbox are never mounted.
	inbox, ok := client.(model_registry.InboxRegistry)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"message": inboxOnlyNFSBentoMLText, "reason": reasonNotSupported})

		return nil, nil
	}

	if err := client.Connect(); err != nil {
		klog.Warningf("Failed to connect model registry for inbox: %v", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"message": err.Error(), "reason": reasonUnavailable})

		return nil, nil
	}

	return &registryHandle{registry: registry, client: client}, inbox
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

		if req.Version == "" {
			generated, err := bentoml.GenerateVersion()
			if err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"message": fmt.Sprintf("Failed to generate version: %v", err)})

				return
			}

			req.Version = *generated
		}

		name, version, err := bentoml.ValidateNameVersion(req.Name, req.Version)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"message": err.Error(), "reason": reasonInvalid})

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
	status, body := storeError(context, err, table, ownersHint)
	c.JSON(status, body)
}

// storeError is respondStoreError's answer without a request to write it to.
func storeError(context string, err error, table storeErrorStatus, ownersHint string) (int, gin.H) {
	message := fmt.Sprintf("%s: %v", context, err)

	var checkErr *bentoml.CheckFailedError
	if stderrors.As(err, &checkErr) {
		return http.StatusUnprocessableEntity, gin.H{
			"message":  message,
			"reason":   reasonCheckFailed,
			"problems": checkErr.Problems,
		}
	}

	for _, e := range table {
		if stderrors.Is(err, e.target) {
			return e.status, gin.H{"message": message, "reason": e.reason}
		}
	}

	if bentoml.IsPermission(err) {
		// Usually root_squash on the export: the API server writes as nobody.
		klog.Warning(message)

		return http.StatusInternalServerError, gin.H{
			"message": fmt.Sprintf("%s: permission denied on the registry's NFS storage; check the NFS export "+
				"options (root_squash / all_squash, anonuid) and %s: %v", context, ownersHint, err),
			"reason": reasonPermissionDenied,
		}
	}

	if status, body, ok := registryError(context, err); ok {
		return status, body
	}

	klog.Error(message)

	return http.StatusInternalServerError, gin.H{"message": message}
}
