package proxies

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/middleware"
)

// postgrestReservedParams are the PostgREST query params that do not filter rows.
var postgrestReservedParams = map[string]struct{}{
	"select":      {},
	"order":       {},
	"limit":       {},
	"offset":      {},
	"columns":     {},
	"on_conflict": {},
}

// rowFilters returns the params of query that filter rows, logic trees included.
func rowFilters(query url.Values) url.Values {
	filters := url.Values{}

	for key, values := range query {
		if _, reserved := postgrestReservedParams[key]; !reserved {
			filters[key] = values
		}
	}

	return filters
}

var callerLookupClient = &http.Client{Timeout: 30 * time.Second}

const (
	ambiguousTargetCode    = "10331"
	targetLookupFailedCode = "10332"
	targetNotFoundCode     = "10333"
)

// targetLookupError means the row a write targets could not be read. Writes
// that depend on that row must not be forwarded.
type targetLookupError struct {
	table string
	// status is PostgREST's response status, 0 when no response came back.
	status int
	err    error
}

func (e *targetLookupError) Error() string {
	if e.status != 0 {
		return fmt.Sprintf("%s lookup returned status %d", e.table, e.status)
	}

	return fmt.Sprintf("%s lookup failed: %v", e.table, e.err)
}

func (e *targetLookupError) Unwrap() error { return e.err }

// validationError keeps a client error from PostgREST (e.g. an expired token)
// as is and reports anything else as a bad gateway.
func (e *targetLookupError) validationError() *validationError {
	status := http.StatusBadGateway
	if e.status >= 400 && e.status < 500 {
		status = e.status
	}

	hint := fmt.Sprintf("the stored %s could not be read; the update was not applied", e.table)
	if e.status != 0 {
		hint = fmt.Sprintf("reading the stored %s returned status %d; the update was not applied", e.table, e.status)
	}

	return &validationError{
		Code:       targetLookupFailedCode,
		Message:    "cannot read the resource to update",
		Hint:       hint,
		HTTPStatus: status,
	}
}

// lookupAsCaller reads the rows of table matching filters with the same
// PostgREST credentials as the caller's proxied request, so row-level security
// limits it to rows the caller can see. It returns at most two rows, enough to
// tell one match from several. Errors are *targetLookupError.
func lookupAsCaller[T any](c *gin.Context, storageURL, table, selectCols string, filters url.Values) ([]T, error) {
	return lookupAsCallerLimit[T](c, storageURL, table, selectCols, filters, 2)
}

// lookupAsCallerLimit is lookupAsCaller with a row limit; limit <= 0 returns
// every matching row.
func lookupAsCallerLimit[T any](
	c *gin.Context, storageURL, table, selectCols string, filters url.Values, limit int,
) ([]T, error) {
	query := url.Values{}
	for key, values := range filters {
		query[key] = values
	}

	query.Set("select", selectCols)

	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}

	req, err := http.NewRequestWithContext(
		c.Request.Context(), http.MethodGet, fmt.Sprintf("%s/%s?%s", storageURL, table, query.Encode()), nil,
	)
	if err != nil {
		return nil, &targetLookupError{table: table, err: err}
	}

	CreatePostgrestAuthModifier(c)(req)
	req.Header.Set("Accept", "application/json")

	resp, err := callerLookupClient.Do(req)
	if err != nil {
		return nil, &targetLookupError{table: table, err: err}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &targetLookupError{table: table, status: resp.StatusCode, err: err}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &targetLookupError{table: table, status: resp.StatusCode}
	}

	var rows []T
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, &targetLookupError{table: table, status: resp.StatusCode, err: err}
	}

	return rows, nil
}

// callerLookupValidationError reports a failed lookupAsCaller. The write it
// guards must not be forwarded.
func callerLookupValidationError(err error) *validationError {
	klog.Warningf("Failed to read the rows a write depends on: %v", err)

	var lookupErr *targetLookupError
	if errors.As(err, &lookupErr) {
		return lookupErr.validationError()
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
	filters := rowFilters(c.Request.URL.Query())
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
