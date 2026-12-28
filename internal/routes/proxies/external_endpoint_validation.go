package proxies

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/gin-gonic/gin"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/callerlookup"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	externalEndpointKind = "external endpoint"

	externalEndpointInvalidPayloadCode = "10231"
	externalEndpointInvalidNameCode    = "10232"
	externalEndpointInvalidURLCode     = "10235"
	externalEndpointInvalidTimeoutCode = "10236"
	externalEndpointRefNotFoundCode    = "10237"
)

// validateExternalEndpoint enforces the metadata.name contract at the API
// boundary.
//
// The name is an identity, not a label: getExternalEndpointRoutePath pastes it
// verbatim into the Kong route path, into the service URL handed back to the
// user, and into the gateway plugin's route_prefix, and BuildNeutreeACLGroup
// pastes it into the ACL group. A name carrying a space or a non-ASCII rune is
// percent-encoded by the client, so it matches no Kong route: the resource is
// created, reads back fine, advertises a URL, and answers 404 forever. UI
// validation cannot be the only guard, because the CLI and every other caller
// reach the same table (NEU-714).
//
// A human-readable name belongs in metadata.display_name, which this leaves
// alone.
//
// It also checks spec.upstreams[*].upstream.url, spec.upstreams[*].endpoint_ref
// and spec.timeout, which would otherwise only fail later in the gateway sync
// or as a raw database error (NEU-856).
func validateExternalEndpoint(storageURL string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method != http.MethodPost && c.Request.Method != http.MethodPatch {
			c.Next()

			return
		}

		body, err := readAndRestoreBody(c.Request)
		if err != nil {
			rejectValidation(c, invalidExternalEndpointPayloadError(err.Error()))

			return
		}

		// An empty body is PostgREST's to reject, and it says so better than a
		// name check could.
		if len(bytes.TrimSpace(body)) == 0 {
			c.Next()

			return
		}

		payloads, err := decodeResourcePayloads(body)
		if err != nil {
			rejectValidation(c, invalidExternalEndpointPayloadError(err.Error()))

			return
		}

		for _, payload := range payloads {
			metadata, validationErr := decodeExternalEndpointMetadata(payload)
			if validationErr == nil {
				validationErr = validateExternalEndpointName(metadata, c.Request.Method)
			}

			if validationErr == nil {
				validationErr = validateExternalEndpointSpec(c, storageURL, metadata, payload)
			}

			if validationErr != nil {
				rejectValidation(c, validationErr)

				return
			}
		}

		c.Next()
	}
}

// externalEndpointMetadata is the metadata a write carries. Name stays raw so a
// PATCH can tell an absent name from an explicit empty or null one.
type externalEndpointMetadata struct {
	v1.Metadata

	Name json.RawMessage `json:"name"`
}

func decodeExternalEndpointMetadata(payload map[string]json.RawMessage) (externalEndpointMetadata, *validationError) {
	var metadata externalEndpointMetadata

	if raw, ok := payload["metadata"]; ok {
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return metadata, invalidExternalEndpointPayloadError(err.Error())
		}
	}

	return metadata, nil
}

// validateExternalEndpointName checks the name a single payload carries.
//
// A POST must name the resource it creates. A PATCH is judged only on what it
// actually sends: a patch that does not touch metadata.name leaves the name
// alone, and a soft delete has to keep working even for a resource whose name
// predates this check -- otherwise a bad name would be undeletable through the
// API.
func validateExternalEndpointName(metadata externalEndpointMetadata, method string) *validationError {
	if method == http.MethodPatch && (metadata.Name == nil || metadata.DeletionTimestamp != "") {
		return nil
	}

	var name string
	if metadata.Name != nil {
		if err := json.Unmarshal(metadata.Name, &name); err != nil {
			return invalidExternalEndpointPayloadError(err.Error())
		}
	}

	if err := v1.ValidateResourceName(externalEndpointKind, name); err != nil {
		return invalidExternalEndpointNameError(err.Error())
	}

	return nil
}

// validateExternalEndpointSpec checks the spec fields the payload carries. A
// PATCH without spec, or a soft delete, is left alone so that a resource
// stored before these checks can still be renamed or deleted.
func validateExternalEndpointSpec(
	c *gin.Context,
	storageURL string,
	metadata externalEndpointMetadata,
	payload map[string]json.RawMessage,
) *validationError {
	r := c.Request

	if r.Method == http.MethodPatch && metadata.DeletionTimestamp != "" {
		return nil
	}

	specRaw, ok := payload["spec"]
	if !ok || isJSONNull(specRaw) {
		return nil
	}

	var spec map[string]json.RawMessage
	if err := json.Unmarshal(specRaw, &spec); err != nil {
		return invalidExternalEndpointPayloadError(err.Error())
	}

	if validationErr := validateExternalEndpointTimeout(spec["timeout"]); validationErr != nil {
		return validationErr
	}

	if validationErr := validateExternalEndpointModelRoutes(spec["model_routes"]); validationErr != nil {
		return validationErr
	}

	upstreamsRaw, ok := spec["upstreams"]
	if !ok || isJSONNull(upstreamsRaw) {
		return nil
	}

	var upstreams []v1.ExternalEndpointUpstreamEntry
	if err := json.Unmarshal(upstreamsRaw, &upstreams); err != nil {
		return invalidExternalEndpointPayloadError(err.Error())
	}

	type endpointRef struct {
		index int
		name  string
	}

	var refs []endpointRef

	for i := range upstreams {
		entry := &upstreams[i]

		if entry.Upstream != nil {
			if err := v1.ValidateSupportedProtocols(entry.Upstream.SupportedProtocols); err != nil {
				return invalidExternalEndpointPayloadError(fmt.Sprintf("spec.upstreams[%d].upstream.supported_protocols: %v", i, err))
			}
		}

		if entry.EndpointRef != nil {
			if *entry.EndpointRef == "" {
				return externalEndpointRefNotFoundError(fmt.Sprintf("spec.upstreams[%d].endpoint_ref must name an endpoint", i))
			}

			refs = append(refs, endpointRef{index: i, name: *entry.EndpointRef})

			continue
		}

		if entry.Upstream == nil {
			continue
		}

		// The parse error echoes the URL, which may embed a credential (NEU-653).
		if _, err := util.ParseURLComponents(entry.Upstream.URL); err != nil {
			return invalidExternalEndpointURLError(i)
		}
	}

	if len(refs) == 0 {
		return nil
	}

	targets, validationErr := externalEndpointWriteTargets(c, storageURL, metadata.Workspace)
	if validationErr != nil {
		return validationErr
	}

	checked := make(map[[2]string]bool)

	for _, ref := range refs {
		for _, workspace := range targets.workspaces {
			key := [2]string{workspace, ref.name}
			if checked[key] || targets.stored[key] {
				continue
			}

			checked[key] = true

			if validationErr := validateExternalEndpointRef(c, storageURL, ref.index, ref.name, workspace); validationErr != nil {
				return validationErr
			}
		}
	}

	return nil
}

// validateExternalEndpointTimeout accepts an omitted or null timeout (the
// gateway default) or an integer that fits the INTEGER column. It refuses
// rather than clamps, so the stored value is always the one the caller sent.
func validateExternalEndpointTimeout(raw json.RawMessage) *validationError {
	if raw == nil || isJSONNull(raw) {
		return nil
	}

	value, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	if err != nil || value < 1 || value > v1.MaxExternalEndpointTimeoutMs {
		return invalidExternalEndpointTimeoutError()
	}

	return nil
}

func validateExternalEndpointModelRoutes(raw json.RawMessage) *validationError {
	if raw == nil || isJSONNull(raw) {
		return nil
	}

	var routes []v1.ExternalEndpointModelRoute
	if err := json.Unmarshal(raw, &routes); err != nil {
		return invalidExternalEndpointPayloadError(err.Error())
	}

	for i := range routes {
		if err := v1.ValidateModelDefaultParameters(routes[i].DefaultParameters); err != nil {
			return invalidExternalEndpointPayloadError(fmt.Sprintf("spec.model_routes[%d].default_parameters: %v", i, err))
		}
	}

	return nil
}

// externalEndpointRefTargets is what the endpoint_refs of one write are
// checked against.
type externalEndpointRefTargets struct {
	// workspaces are the workspaces each endpoint_ref must resolve in.
	workspaces []string
	// stored holds the {workspace, endpoint_ref} pairs that every row a PATCH
	// targets in that workspace already stores. Such a ref is not checked
	// again: the endpoint it names may have been deleted since, which the
	// controller reports in the status, and an unrelated edit must still save.
	stored map[[2]string]bool
}

// externalEndpointWriteTargets returns the workspaces and stored refs for the
// endpoint_refs of a write. A PATCH reads the rows its filters match as the
// caller, so a row the caller cannot see does not count.
func externalEndpointWriteTargets(c *gin.Context, storageURL, workspace string) (externalEndpointRefTargets, *validationError) {
	if c.Request.Method != http.MethodPatch {
		if workspace == "" {
			workspace = defaultWorkspace
		}

		return externalEndpointRefTargets{workspaces: []string{workspace}}, nil
	}

	filters := callerlookup.RowFilters(c.Request.URL.Query())
	if len(filters) == 0 {
		if workspace != "" {
			return externalEndpointRefTargets{workspaces: []string{workspace}}, nil
		}

		return externalEndpointRefTargets{}, invalidExternalEndpointPayloadError("external endpoint lookup filters are required for PATCH")
	}

	rows, err := callerlookup.Rows[v1.ExternalEndpoint](
		c, storageURL, storage.EXTERNAL_ENDPOINT_TABLE, "metadata,spec", filters, 0)
	if err != nil {
		return externalEndpointRefTargets{}, callerLookupValidationError(err)
	}

	targets := externalEndpointRefTargets{stored: make(map[[2]string]bool)}
	if workspace != "" {
		targets.workspaces = []string{workspace}
	}

	rowsIn := make(map[string]int)
	holders := make(map[[2]string]int)

	for i := range rows {
		rowWorkspace := rows[i].GetWorkspace()
		if rowWorkspace == "" {
			rowWorkspace = defaultWorkspace
		}

		// A row moving to another workspace has to resolve its refs there.
		if workspace != "" && rowWorkspace != workspace {
			return externalEndpointRefTargets{workspaces: targets.workspaces}, nil
		}

		if workspace == "" && rowsIn[rowWorkspace] == 0 {
			targets.workspaces = append(targets.workspaces, rowWorkspace)
		}

		rowsIn[rowWorkspace]++

		if rows[i].Spec == nil {
			continue
		}

		held := make(map[string]bool)

		for _, entry := range rows[i].Spec.Upstreams {
			if entry.EndpointRef == nil || held[*entry.EndpointRef] {
				continue
			}

			held[*entry.EndpointRef] = true
			holders[[2]string{rowWorkspace, *entry.EndpointRef}]++
		}
	}

	for key, count := range holders {
		if count == rowsIn[key[0]] {
			targets.stored[key] = true
		}
	}

	return targets, nil
}

// validateExternalEndpointRef requires the referenced internal endpoint to be
// visible to the caller in the workspace and not be soft-deleted. A reference
// that breaks later is reported by the controller in the external endpoint
// status.
func validateExternalEndpointRef(c *gin.Context, storageURL string, index int, ref, workspace string) *validationError {
	filters := url.Values{
		"metadata->>name":      {"eq." + ref},
		"metadata->>workspace": {"eq." + workspace},
	}

	endpoints, err := callerlookup.Rows[v1.Endpoint](c, storageURL, storage.ENDPOINT_TABLE, "metadata", filters, 0)
	if err != nil {
		return callerLookupValidationError(err)
	}

	for i := range endpoints {
		if endpoints[i].GetDeletionTimestamp() == "" {
			return nil
		}
	}

	return externalEndpointRefNotFoundError(
		fmt.Sprintf("spec.upstreams[%d].endpoint_ref: endpoint %s/%s not found", index, workspace, ref),
	)
}

// decodeResourcePayloads accepts both shapes PostgREST takes: a single resource
// object and an array of them.
func decodeResourcePayloads(body []byte) ([]map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var payloads []map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &payloads); err != nil {
			return nil, err
		}

		return payloads, nil
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, err
	}

	return []map[string]json.RawMessage{payload}, nil
}

// readAndRestoreBody consumes the request body and puts it back, so the proxy
// handler downstream still sees an unread body of the declared length.
func readAndRestoreBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}

	if err := r.Body.Close(); err != nil {
		return nil, err
	}

	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))

	return body, nil
}

func invalidExternalEndpointPayloadError(hint string) *validationError {
	return &validationError{
		Code:    externalEndpointInvalidPayloadCode,
		Message: "invalid external endpoint payload",
		Hint:    hint,
	}
}

func invalidExternalEndpointNameError(hint string) *validationError {
	return &validationError{
		Code:    externalEndpointInvalidNameCode,
		Message: "invalid external endpoint name",
		Hint:    hint + "; use metadata.display_name for a human-readable name",
	}
}

func invalidExternalEndpointURLError(index int) *validationError {
	return &validationError{
		Code:    externalEndpointInvalidURLCode,
		Message: "invalid external endpoint upstream url",
		Hint:    fmt.Sprintf("spec.upstreams[%d].upstream.url must be an absolute http or https URL with a host", index),
	}
}

func invalidExternalEndpointTimeoutError() *validationError {
	return &validationError{
		Code:    externalEndpointInvalidTimeoutCode,
		Message: "invalid external endpoint timeout",
		Hint: fmt.Sprintf("spec.timeout must be an integer number of milliseconds from 1 to %d; omit it to use the default of %d",
			v1.MaxExternalEndpointTimeoutMs, v1.DefaultExternalEndpointTimeoutMs),
	}
}

func externalEndpointRefNotFoundError(hint string) *validationError {
	return &validationError{
		Code:    externalEndpointRefNotFoundCode,
		Message: "external endpoint endpoint_ref not found",
		Hint:    hint,
	}
}
