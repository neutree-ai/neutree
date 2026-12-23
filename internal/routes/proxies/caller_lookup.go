package proxies

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/pkg/callerlookup"
)

const (
	ambiguousTargetCode    = "10331"
	targetLookupFailedCode = "10332"
	targetNotFoundCode     = "10333"
)

// lookupFailureError keeps a client error from PostgREST (e.g. an expired
// token) as is and reports anything else as a bad gateway.
func lookupFailureError(e *callerlookup.Error) *validationError {
	status := http.StatusBadGateway
	if e.Status >= 400 && e.Status < 500 {
		status = e.Status
	}

	hint := fmt.Sprintf("the stored %s could not be read; the update was not applied", e.Table)
	if e.Status != 0 {
		hint = fmt.Sprintf("reading the stored %s returned status %d; the update was not applied", e.Table, e.Status)
	}

	return &validationError{
		Code:       targetLookupFailedCode,
		Message:    "cannot read the resource to update",
		Hint:       hint,
		HTTPStatus: status,
	}
}

// lookupAsCaller reads the rows of table matching filters as the caller. It
// returns at most two rows, enough to tell one match from several. Errors are
// *callerlookup.Error.
func lookupAsCaller[T any](c *gin.Context, storageURL, table, selectCols string, filters url.Values) ([]T, error) {
	return callerlookup.Rows[T](c, storageURL, table, selectCols, filters, 2)
}

// callerLookupValidationError reports a failed lookupAsCaller. The write it
// guards must not be forwarded.
func callerLookupValidationError(err error) *validationError {
	klog.Warningf("Failed to read the rows a write depends on: %v", err)

	var lookupErr *callerlookup.Error
	if errors.As(err, &lookupErr) {
		return lookupFailureError(lookupErr)
	}

	return internalServerValidationError()
}

// ambiguousTargetError refuses a write whose filters match more than one row
// when the write may only target one.
func ambiguousTargetError(resource string) *validationError {
	return singleTargetError(resource, "the filters match more than one resource")
}

func missingTargetFilterError(resource string) *validationError {
	return singleTargetError(resource, "the request has no filters")
}

func singleTargetError(resource, message string) *validationError {
	return &validationError{
		Code:    ambiguousTargetCode,
		Message: message,
		Hint:    fmt.Sprintf("the request must target exactly one %s", resource),
	}
}

func targetNotFoundError(resource string) *validationError {
	return &validationError{
		Code:       targetNotFoundCode,
		Message:    fmt.Sprintf("%s not found", resource),
		Hint:       fmt.Sprintf("no %s visible to the caller matches the filters", resource),
		HTTPStatus: http.StatusNotFound,
	}
}

// resolveSingleTarget reads, as the caller, the one row the request's filters
// select. It returns nil without error when the caller can see no such row.
func resolveSingleTarget[T any](c *gin.Context, storageURL, table, resource, selectCols string) (*T, *validationError) {
	filters := callerlookup.RowFilters(c.Request.URL.Query())
	if len(filters) == 0 {
		return nil, missingTargetFilterError(resource)
	}

	rows, err := lookupAsCaller[T](c, storageURL, table, selectCols, filters)
	if err != nil {
		return nil, callerLookupValidationError(err)
	}

	switch len(rows) {
	case 0:
		return nil, nil
	case 1:
		return &rows[0], nil
	default:
		return nil, ambiguousTargetError(resource)
	}
}

// metadataRow is the part of a row that names it.
type metadataRow struct {
	Metadata *v1.Metadata `json:"metadata"`
}

// resolvedTargetKey is the gin context key of the row an earlier handler of the
// request resolved in table.
func resolvedTargetKey(table string) string {
	return "resolved_target:" + table
}

// deletionTarget resolves a soft-delete target as the caller, so dependents are
// only counted, with the service role, for a row the caller can see.
func deletionTarget(storageURL, table, resource string) middleware.DeletionTargetResolver {
	return func(c *gin.Context) (string, string, bool) {
		if metadata, ok := c.Value(resolvedTargetKey(table)).(*v1.Metadata); ok {
			return metadata.Workspace, metadata.Name, true
		}

		row, validationErr := resolveSingleTarget[metadataRow](c, storageURL, table, resource, "metadata")
		if validationErr == nil && (row == nil || row.Metadata == nil) {
			validationErr = targetNotFoundError(resource)
		}

		if validationErr != nil {
			rejectValidation(c, validationErr)
			return "", "", false
		}

		return row.Metadata.Workspace, row.Metadata.Name, true
	}
}
