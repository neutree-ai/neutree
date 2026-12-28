package proxies

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/utils/request"
	"github.com/neutree-ai/neutree/pkg/callerlookup"
)

// FieldSelector defines which fields to include or exclude in responses
type FieldSelector struct {
	// Fields to exclude from response, using dot-separated paths as keys
	ExcludeFields map[string]struct{}
}

// MethodConfig configures behavior for a specific HTTP method
type MethodConfig struct {
	// Whether this method is enabled
	Enabled bool

	// Field selection configuration for response filtering
	FieldSelector *FieldSelector

	// Optional custom handler, overrides default proxy behavior if set
	CustomHandler gin.HandlerFunc
}

// ResourceProxyConfig defines configuration for proxying a resource
type ResourceProxyConfig struct {
	// Resource name for routing
	ResourceName string

	// PostgREST table or view name
	TableName string

	// Configuration per HTTP method
	Methods map[string]*MethodConfig
}

// filterJSONFields removes fields from a JSON object based on dot-separated paths
func filterJSONFields(data interface{}, excludeFields map[string]struct{}) interface{} {
	if len(excludeFields) == 0 {
		return data
	}

	switch v := data.(type) {
	case map[string]interface{}:
		return filterObject(v, excludeFields, "")
	case []interface{}:
		result := make([]interface{}, len(v))
		for i, item := range v {
			result[i] = filterJSONFields(item, excludeFields)
		}

		return result
	default:
		return data
	}
}

// filterObject filters a JSON object recursively
func filterObject(obj map[string]interface{}, excludeFields map[string]struct{}, currentPath string) map[string]interface{} {
	result := make(map[string]interface{})

	for key, value := range obj {
		fieldPath := key
		if currentPath != "" {
			fieldPath = currentPath + "." + key
		}

		// Check if this field should be excluded using O(1) map lookup
		if _, shouldExclude := excludeFields[fieldPath]; shouldExclude {
			continue
		}

		// Recursively filter nested objects and arrays
		switch v := value.(type) {
		case map[string]interface{}:
			result[key] = filterObject(v, excludeFields, fieldPath)
		case []interface{}:
			filtered := make([]interface{}, len(v))

			for i, item := range v {
				if itemObj, ok := item.(map[string]interface{}); ok {
					filtered[i] = filterObject(itemObj, excludeFields, fieldPath)
				} else {
					filtered[i] = item
				}
			}

			result[key] = filtered
		default:
			result[key] = value
		}
	}

	return result
}

// Masking and backfill must preserve numbers when re-encoding arbitrary JSON fields.
func decodeResourceJSON(body []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	if err := dec.Decode(dst); err != nil {
		return err
	}

	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing input")
	}

	return nil
}

// filterResponseBody reads the response body, filters fields, and returns the modified body
func filterResponseBody(body io.ReadCloser, excludeFields map[string]struct{}) ([]byte, error) {
	defer body.Close()

	bodyBytes, err := io.ReadAll(body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if len(bodyBytes) == 0 {
		return bodyBytes, nil
	}

	var data interface{}
	if err := decodeResourceJSON(bodyBytes, &data); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response body: %w", err)
	}

	filtered := filterJSONFields(data, excludeFields)

	filteredBytes, err := json.Marshal(filtered)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal filtered response: %w", err)
	}

	return filteredBytes, nil
}

// dropErrorDetails removes "details" from a PostgREST error body. PostgreSQL
// puts row values there (e.g. "Failing row contains (...)" or the duplicate
// key), which can include masked fields; code, message and hint do not.
func dropErrorDetails(body []byte) []byte {
	var errBody map[string]json.RawMessage
	if err := json.Unmarshal(body, &errBody); err != nil {
		return body
	}

	if _, ok := errBody["details"]; !ok {
		return body
	}

	delete(errBody, "details")

	filtered, err := json.Marshal(errBody)
	if err != nil {
		return body
	}

	return filtered
}

// responseCapture captures the response body and status code
type responseCapture struct {
	gin.ResponseWriter
	body       *bytes.Buffer
	statusCode int
}

func (w *responseCapture) Write(b []byte) (int, error) {
	return w.body.Write(b)
}

func (w *responseCapture) WriteHeader(statusCode int) {
	w.statusCode = statusCode
}

func (w *responseCapture) WriteString(s string) (int, error) {
	return w.body.WriteString(s)
}

// structTagConfig holds everything the resource proxy derives from a resource
// struct's tags in a single reflection pass.
type structTagConfig struct {
	// excludeFields are JSON paths of fields tagged api:"-" (masked in responses).
	excludeFields map[string]struct{}
	// arrayMergeKeys maps an array field's JSON path (e.g. "spec.upstreams") to
	// the candidate identity paths of its elements, from the mergekey tag.
	arrayMergeKeys map[string][]string
	// arrayPaths records every slice-of-struct field path, for validation.
	arrayPaths map[string]struct{}
}

// extractStructTagConfig walks a resource struct type once and collects the
// masked-field paths and array identity keys. It panics if an array contains a
// masked field but declares no mergekey tag: backfilling such an array by
// index leaks one element's masked value into another after a delete/reorder
// (NEU-592), so that configuration must fail at startup, not in production.
func extractStructTagConfig(t reflect.Type) structTagConfig {
	cfg := structTagConfig{
		excludeFields:  make(map[string]struct{}),
		arrayMergeKeys: make(map[string][]string),
		arrayPaths:     make(map[string]struct{}),
	}

	extractStructTagsRecursive(t, "", &cfg)

	for excludedPath := range cfg.excludeFields {
		for arrayPath := range cfg.arrayPaths {
			if !strings.HasPrefix(excludedPath, arrayPath+".") {
				continue
			}

			// An array that is itself masked gets merged wholesale, so its
			// elements never go through per-element pairing.
			if _, wholeArrayMasked := cfg.excludeFields[arrayPath]; wholeArrayMasked {
				continue
			}

			if _, ok := cfg.arrayMergeKeys[arrayPath]; !ok {
				panic(fmt.Sprintf(
					"resource type %s: array %q contains masked field %q but has no mergekey tag declaring its element identity",
					t, arrayPath, excludedPath,
				))
			}
		}
	}

	return cfg
}

func extractTopLevelJSONFields(t reflect.Type) []string {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	if t.Kind() != reflect.Struct {
		return nil
	}

	fields := make([]string, 0, t.NumField())

	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		if !field.IsExported() {
			continue
		}

		jsonTag := field.Tag.Get("json")
		if jsonTag == "" || jsonTag == "-" {
			continue
		}

		jsonName := strings.Split(jsonTag, ",")[0]
		if jsonName == "" {
			continue
		}

		fields = append(fields, jsonName)
	}

	return fields
}

// extractStructTagsRecursive walks struct fields and records api:"-" masked
// paths, slice-of-struct paths, and mergekey identity declarations.
func extractStructTagsRecursive(t reflect.Type, prefix string, cfg *structTagConfig) {
	// Handle pointer types
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}

	// Only process struct types
	if t.Kind() != reflect.Struct {
		return
	}

	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)

		// Skip unexported fields
		if !field.IsExported() {
			continue
		}

		// Get json tag to determine field name in JSON
		jsonTag := field.Tag.Get("json")
		if jsonTag == "" || jsonTag == "-" {
			continue
		}

		// Parse json tag
		jsonName := strings.Split(jsonTag, ",")[0]

		// Build the full path
		var fieldPath string
		if prefix == "" {
			fieldPath = jsonName
		} else {
			fieldPath = prefix + "." + jsonName
		}

		// Check if this field has api:"-" tag
		apiTag := field.Tag.Get("api")
		if apiTag == "-" {
			cfg.excludeFields[fieldPath] = struct{}{}
		}

		// Recursively process nested structs and slices
		fieldType := field.Type
		if fieldType.Kind() == reflect.Ptr {
			fieldType = fieldType.Elem()
		}

		if fieldType.Kind() == reflect.Slice {
			if mergeKeyTag := field.Tag.Get("mergekey"); mergeKeyTag != "" {
				cfg.arrayMergeKeys[fieldPath] = strings.Split(mergeKeyTag, ",")
			}

			fieldType = fieldType.Elem()
			if fieldType.Kind() == reflect.Ptr {
				fieldType = fieldType.Elem()
			}

			if fieldType.Kind() == reflect.Struct {
				cfg.arrayPaths[fieldPath] = struct{}{}
			}
		}

		if fieldType.Kind() == reflect.Struct {
			extractStructTagsRecursive(fieldType, fieldPath, cfg)
		}
	}
}

// mergeExcludedFields merges excluded fields from source into target.
// Only merges fields that are in excludeFields and missing in target.
// arrayMergeKeys maps an array field path (e.g. "spec.upstreams") to the
// candidate identity paths of its elements (from the mergekey struct tag);
// arrays listed there are merged by element identity instead of by index.
func mergeExcludedFields(target, source map[string]interface{}, excludeFields map[string]struct{}, arrayMergeKeys map[string][]string) {
	mergeExcludedFieldsRecursive(target, source, excludeFields, arrayMergeKeys, "")
}

// mergeExcludedFieldsRecursive recursively merges excluded fields
func mergeExcludedFieldsRecursive(
	target, source map[string]interface{}, excludeFields map[string]struct{}, arrayMergeKeys map[string][]string, currentPath string,
) {
	for key, sourceValue := range source {
		fieldPath := key
		if currentPath != "" {
			fieldPath = currentPath + "." + key
		}

		// Check if this field is an excluded field
		if _, isExcluded := excludeFields[fieldPath]; isExcluded {
			// If target doesn't have this field or it's empty, merge from source
			if targetValue, exists := target[key]; !exists || isEmptyValue(targetValue) {
				target[key] = sourceValue
			} else {
				backfillLoginPair(targetValue, sourceValue)
			}

			continue
		}

		// Recursively merge nested objects
		if sourceMap, ok := sourceValue.(map[string]interface{}); ok {
			if targetMap, ok := target[key].(map[string]interface{}); ok {
				mergeExcludedFieldsRecursive(targetMap, sourceMap, excludeFields, arrayMergeKeys, fieldPath)
			} else if !ok && target[key] == nil && currentPath != "" && subtreeHasExcludedField(excludeFields, fieldPath) {
				// The PATCH omits (or nulls) this key under a subtree it does
				// replace. Create the intermediate map only when it leads to
				// an excluded field; otherwise an omitted config object would
				// be resurrected as an empty map (e.g. spec.config.metrics)
				// in storage. Top-level keys are never fabricated: columns the
				// PATCH does not provide are left untouched by the storage
				// layer, so masked fields under them survive without backfill.
				target[key] = make(map[string]interface{})
				if targetMap, ok := target[key].(map[string]interface{}); ok {
					mergeExcludedFieldsRecursive(targetMap, sourceMap, excludeFields, arrayMergeKeys, fieldPath)
				}
			}
		}

		// Recursively merge array elements
		if sourceArr, ok := sourceValue.([]interface{}); ok {
			if targetArr, ok := target[key].([]interface{}); ok {
				if identityPaths, hasIdentity := arrayMergeKeys[fieldPath]; hasIdentity {
					// Merge by element identity: pairing by index would leak one
					// element's masked fields into another after a delete/reorder
					// (NEU-592). Elements whose identity is missing from source are
					// left untouched.
					mergeArrayByIdentity(targetArr, sourceArr, identityPaths, excludeFields, arrayMergeKeys, fieldPath)
				} else {
					for i := 0; i < len(sourceArr) && i < len(targetArr); i++ {
						sourceElem, sourceOk := sourceArr[i].(map[string]interface{})
						targetElem, targetOk := targetArr[i].(map[string]interface{})

						if sourceOk && targetOk {
							mergeExcludedFieldsRecursive(targetElem, sourceElem, excludeFields, arrayMergeKeys, fieldPath)
						}
					}
				}
			}
		}
	}
}

// subtreeHasExcludedField reports whether any excluded field path is nested
// below currentPath. Recursing into a subtree with no excluded fields can only
// re-create empty maps, so the intermediate map must not be created.
func subtreeHasExcludedField(excludeFields map[string]struct{}, currentPath string) bool {
	prefix := currentPath + "."
	for path := range excludeFields {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}

	return false
}

// backfillLoginPair keeps the stored half of a masked username/password object
// when the PATCH sends only the other half. An explicit empty value counts as
// sent. Other keys are never backfilled: a stored "auth" could override the
// login the caller just changed.
func backfillLoginPair(target, source interface{}) {
	targetMap, targetOk := target.(map[string]interface{})
	sourceMap, sourceOk := source.(map[string]interface{})

	if !targetOk || !sourceOk || len(targetMap) != 1 {
		return
	}

	for sent, omitted := range map[string]string{"username": "password", "password": "username"} {
		if _, ok := targetMap[sent]; !ok {
			continue
		}

		if stored, ok := sourceMap[omitted]; ok {
			targetMap[omitted] = stored
		}

		return
	}
}

// identifiedElement is an array element that has an identity to pair by.
type identifiedElement struct {
	fields   map[string]interface{}
	identity string
	paired   bool
}

func identifiedElements(arr []interface{}, identityPaths []string) []*identifiedElement {
	elements := make([]*identifiedElement, 0, len(arr))

	for _, item := range arr {
		fields, ok := item.(map[string]interface{})
		if !ok {
			continue
		}

		if identity := elementIdentity(fields, identityPaths); identity != "" {
			elements = append(elements, &identifiedElement{fields: fields, identity: identity})
		}
	}

	return elements
}

// mergeArrayByIdentity merges excluded fields between array elements paired by
// identity value rather than position. Exact matches are paired first; what is
// left is paired ignoring trailing slashes, which do not change where an
// upstream URL points. Duplicate identities are paired in order of occurrence;
// target elements without an identity or without a matching source element are
// skipped.
func mergeArrayByIdentity(
	targetArr, sourceArr []interface{}, identityPaths []string,
	excludeFields map[string]struct{}, arrayMergeKeys map[string][]string, fieldPath string,
) {
	targets := identifiedElements(targetArr, identityPaths)
	sources := identifiedElements(sourceArr, identityPaths)

	exact := func(identity string) string { return identity }
	ignoreTrailingSlash := func(identity string) string { return strings.TrimRight(identity, "/") }

	for _, normalize := range []func(string) string{exact, ignoreTrailingSlash} {
		candidates := make(map[string][]*identifiedElement)

		for _, source := range sources {
			if !source.paired {
				key := normalize(source.identity)
				candidates[key] = append(candidates[key], source)
			}
		}

		for _, target := range targets {
			key := normalize(target.identity)
			if target.paired || len(candidates[key]) == 0 {
				continue
			}

			source := candidates[key][0]
			candidates[key] = candidates[key][1:]
			target.paired, source.paired = true, true

			mergeExcludedFieldsRecursive(target.fields, source.fields, excludeFields, arrayMergeKeys, fieldPath)
		}
	}
}

// elementIdentity resolves the first non-empty identity value of an array
// element. Each candidate path is a dot-separated route into nested objects
// (e.g. "upstream.url"). The matched path is included in the returned key so
// that different identity fields never collide with each other.
func elementIdentity(elem map[string]interface{}, identityPaths []string) string {
	for _, path := range identityPaths {
		var current interface{} = elem

		for _, part := range strings.Split(path, ".") {
			currentMap, ok := current.(map[string]interface{})
			if !ok {
				current = nil
				break
			}

			current = currentMap[part]
		}

		if s, ok := current.(string); ok && s != "" {
			return path + "=" + s
		}
	}

	return ""
}

// isEmptyValue checks if a value is considered empty
func isEmptyValue(v interface{}) bool {
	if v == nil {
		return true
	}

	switch val := v.(type) {
	case string:
		return val == ""
	case map[string]interface{}:
		return len(val) == 0
	case []interface{}:
		return len(val) == 0
	default:
		return false
	}
}

// maskedTopLevelColumns returns the top-level columns that hold excluded
// fields, e.g. "spec" for "spec.credentials".
func maskedTopLevelColumns(excludeFields map[string]struct{}) map[string]struct{} {
	columns := make(map[string]struct{})
	for fieldPath := range excludeFields {
		columns[strings.SplitN(fieldPath, ".", 2)[0]] = struct{}{}
	}

	return columns
}

// buildSelectParam builds PostgREST select parameter for excluded fields
// For example, if excludeFields contains "spec.credentials", it returns "spec"
func buildSelectParam(excludeFields map[string]struct{}) string {
	columns := maskedTopLevelColumns(excludeFields)

	fields := make([]string, 0, len(columns))
	for field := range columns {
		fields = append(fields, field)
	}

	return strings.Join(fields, ",")
}

func filterPayloadToTopLevelFields(bodyBytes []byte, topLevelFields []string) ([]byte, error) {
	if len(topLevelFields) == 0 || len(bytes.TrimSpace(bodyBytes)) == 0 {
		return bodyBytes, nil
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &payload); err != nil {
		return nil, fmt.Errorf("failed to parse request body: %w", err)
	}

	filteredPayload := make(map[string]json.RawMessage, len(payload))

	for _, field := range topLevelFields {
		value, ok := payload[field]
		if !ok {
			continue
		}

		filteredPayload[field] = value
	}

	filteredBodyBytes, err := json.Marshal(filteredPayload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request body: %w", err)
	}

	return filteredBodyBytes, nil
}

func filterPatchPayloadToTopLevelFields(req *http.Request, topLevelFields []string) error {
	if req.Body == nil {
		return nil
	}

	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		return fmt.Errorf("failed to read request body: %w", err)
	}

	req.Body.Close()

	filteredBodyBytes, err := filterPayloadToTopLevelFields(bodyBytes, topLevelFields)
	if err != nil {
		return err
	}

	req.Body = io.NopCloser(bytes.NewReader(filteredBodyBytes))
	req.ContentLength = int64(len(filteredBodyBytes))
	req.Header.Set("Content-Length", fmt.Sprintf("%d", len(filteredBodyBytes)))

	return nil
}

var errAmbiguousBackfill = errors.New("the filters match more than one resource")

// maskedResource is what the PATCH backfill needs to know about a resource
// with masked fields.
type maskedResource struct {
	table          string
	excludeFields  map[string]struct{}
	arrayMergeKeys map[string][]string
	// columns are the top-level columns that hold masked fields.
	columns map[string]struct{}
	// columnsSelect selects columns, for the backfill lookup.
	columnsSelect string
}

// fetchCurrentResource fetches the masked columns of the row a PATCH targets.
// It reads with the caller's own token: a service-role lookup could match a
// row the caller cannot see and copy its masked values into the caller's row.
func fetchCurrentResource(c *gin.Context, storageURL string, r *maskedResource) (map[string]interface{}, error) {
	// Without filters the PATCH may touch every row the caller can see.
	filters := callerlookup.RowFilters(c.Request.URL.Query())
	if len(filters) == 0 {
		return nil, errAmbiguousBackfill
	}

	resources, err := lookupAsCaller[map[string]interface{}](c, storageURL, r.table, r.columnsSelect, filters)
	if err != nil {
		return nil, err
	}

	switch len(resources) {
	case 0:
		return nil, nil
	case 1:
		return resources[0], nil
	default:
		return nil, errAmbiguousBackfill
	}
}

// writesMaskedColumn reports whether a PATCH body replaces a top-level column
// that holds masked fields, the only case that needs a backfill.
func (r *maskedResource) writesMaskedColumn(requestBody map[string]interface{}) bool {
	for column := range r.columns {
		if _, ok := requestBody[column]; ok {
			return true
		}
	}

	return false
}

// CreateStructProxyHandler creates a proxy handler that filters response based on struct api tags
// The struct type T is used only for configuration extraction at initialization time
// At runtime, responses are filtered using map-based JSON filtering for performance
//
// For a resource with masked fields it also installs the query guard on group,
// so the guard runs before any per-route validator registered afterwards.
func CreateStructProxyHandler[T any](group gin.IRoutes, deps *Dependencies, tableName string) gin.HandlerFunc {
	// Extract exclude fields from struct type at initialization time (compile-time type safety)
	var zero T
	structType := reflect.TypeOf(zero)
	tagConfig := extractStructTagConfig(structType)
	excludeFields := tagConfig.excludeFields
	arrayMergeKeys := tagConfig.arrayMergeKeys
	topLevelFields := extractTopLevelJSONFields(structType)

	if guard := newSensitiveQueryGuard(excludeFields); guard != nil {
		group.Use(guard.middleware)
	}

	masked := &maskedResource{
		table:          tableName,
		excludeFields:  excludeFields,
		arrayMergeKeys: arrayMergeKeys,
		columns:        maskedTopLevelColumns(excludeFields),
		columnsSelect:  buildSelectParam(excludeFields),
	}

	return func(c *gin.Context) {
		if c.Request.Method == "PATCH" {
			if err := filterPatchPayloadToTopLevelFields(c.Request, topLevelFields); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{
					"error": err.Error(),
				})

				return
			}
		}

		// Handle PATCH requests with excluded fields backfilling
		if c.Request.Method == "PATCH" && len(excludeFields) > 0 {
			handlePatchWithBackfill(c, deps, masked)
			return
		}

		// Create proxy handler
		proxyHandler := CreatePostgrestProxyHandler(deps.StorageAccessURL, tableName, CreatePostgrestAuthModifier(c))

		// If no field filtering is needed, use proxy directly
		if len(excludeFields) == 0 {
			proxyHandler(c)
			return
		}

		proxyWithMaskedResponse(c, proxyHandler, excludeFields)
	}
}

// proxyWithMaskedResponse runs proxyHandler and masks excluded fields in a
// successful response body, including write representations.
func proxyWithMaskedResponse(c *gin.Context, proxyHandler gin.HandlerFunc, excludeFields map[string]struct{}) {
	responseWriter := &responseCapture{
		ResponseWriter: c.Writer,
		body:           &bytes.Buffer{},
		statusCode:     http.StatusOK,
	}
	c.Writer = responseWriter

	proxyHandler(c)

	c.Writer = responseWriter.ResponseWriter

	if responseWriter.statusCode < 200 || responseWriter.statusCode >= 300 {
		c.Writer.Header().Del("Content-Length")
		c.Data(responseWriter.statusCode, c.Writer.Header().Get("Content-Type"), dropErrorDetails(responseWriter.body.Bytes()))

		return
	}

	filteredBody, err := filterResponseBody(io.NopCloser(responseWriter.body), excludeFields)
	if err != nil {
		// Both still describe the upstream body; gin keeps an existing Content-Type.
		c.Writer.Header().Del("Content-Length")
		c.Writer.Header().Del("Content-Type")
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": fmt.Sprintf("Failed to filter response: %v", err),
		})

		return
	}

	// Let c.Data re-calculate Content-Length
	c.Writer.Header().Del("Content-Length")
	c.Data(responseWriter.statusCode, "application/json", filteredBody)
}

// handlePatchWithBackfill handles PATCH requests with excluded fields backfilling
func handlePatchWithBackfill(c *gin.Context, deps *Dependencies, r *maskedResource) {
	// Read request body
	bodyBytes, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("Failed to read request body: %v", err),
		})

		return
	}

	c.Request.Body.Close()

	var requestBody map[string]interface{}
	if err := decodeResourceJSON(bodyBytes, &requestBody); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": fmt.Sprintf("Failed to parse request body: %v", err),
		})

		return
	}

	// Skip backfill for soft delete operations
	if request.IsSoftDeleteRequest(requestBody) {
		// Restore request body and forward directly to PostgREST
		c.Request.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		c.Request.ContentLength = int64(len(bodyBytes))
		c.Request.Header.Set("Content-Length", fmt.Sprintf("%d", len(bodyBytes)))

		proxyHandler := CreatePostgrestProxyHandler(deps.StorageAccessURL, r.table, CreatePostgrestAuthModifier(c))
		proxyWithMaskedResponse(c, proxyHandler, r.excludeFields)

		return
	}

	if r.writesMaskedColumn(requestBody) {
		currentResource, err := fetchCurrentResource(c, deps.StorageAccessURL, r)

		switch {
		case errors.Is(err, errAmbiguousBackfill):
			c.JSON(http.StatusBadRequest, &validationError{
				Code:    ambiguousTargetCode,
				Message: "cannot preserve masked fields",
				Hint:    "a PATCH that writes fields holding secrets must target exactly one resource",
			})

			return
		case err != nil:
			// Forwarding without the stored row would erase its masked fields.
			rejectValidation(c, callerLookupValidationError(err))

			return
		case currentResource != nil:
			mergeExcludedFields(requestBody, currentResource, r.excludeFields, r.arrayMergeKeys)
			klog.V(4).Infof("Backfilled excluded fields for PATCH request")
		}
	}

	// Re-serialize request body
	modifiedBodyBytes, err := json.Marshal(requestBody)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"error": fmt.Sprintf("Failed to marshal request body: %v", err),
		})

		return
	}

	// Replace request body
	c.Request.Body = io.NopCloser(bytes.NewReader(modifiedBodyBytes))
	c.Request.ContentLength = int64(len(modifiedBodyBytes))
	c.Request.Header.Set("Content-Length", fmt.Sprintf("%d", len(modifiedBodyBytes)))

	// Forward to PostgREST
	proxyHandler := CreatePostgrestProxyHandler(deps.StorageAccessURL, r.table, CreatePostgrestAuthModifier(c))
	proxyWithMaskedResponse(c, proxyHandler, r.excludeFields)
}
