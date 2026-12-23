package proxies

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// runExternalEndpointValidation sends one request through the validation
// middleware and reports whether the handler behind it ran, plus what the
// handler saw of the body -- the middleware reads the body, so restoring it is
// part of the contract.
func runExternalEndpointValidation(t *testing.T, method, body string) (*httptest.ResponseRecorder, bool, string) {
	t.Helper()

	return runExternalEndpointValidationWith(t, "", method, "", body)
}

func runExternalEndpointValidationWith(
	t *testing.T,
	storageURL string,
	method, query, body string,
) (*httptest.ResponseRecorder, bool, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var (
		reached  bool
		seenBody string
	)

	engine := gin.New()
	engine.Handle(method, "/api/v1/external_endpoints", validateExternalEndpoint(storageURL), func(c *gin.Context) {
		reached = true

		raw, err := io.ReadAll(c.Request.Body)
		require.NoError(t, err)

		seenBody = string(raw)

		c.Status(http.StatusCreated)
	})

	target := "/api/v1/external_endpoints"
	if query != "" {
		target += "?" + query
	}

	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+sessionJWT)

	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)

	return recorder, reached, seenBody
}

func assertExternalEndpointNameRejected(t *testing.T, recorder *httptest.ResponseRecorder, reached bool) {
	t.Helper()

	assert.False(t, reached, "request must not reach the storage proxy")
	assert.Equal(t, http.StatusBadRequest, recorder.Code)

	var payload validationError
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))

	assert.Equal(t, externalEndpointInvalidNameCode, payload.Code)
	assert.Equal(t, "invalid external endpoint name", payload.Message)
	assert.Contains(t, payload.Hint, "display_name")
}

func assertExternalEndpointPayloadRejected(t *testing.T, recorder *httptest.ResponseRecorder, reached bool) {
	t.Helper()

	assert.False(t, reached, "request must not reach the storage proxy")
	assert.Equal(t, http.StatusBadRequest, recorder.Code)

	var payload validationError
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))

	assert.Equal(t, externalEndpointInvalidPayloadCode, payload.Code)
	assert.Equal(t, "invalid external endpoint payload", payload.Message)
}

func TestValidateExternalEndpointCreateName(t *testing.T) {
	// The matrix NEU-714 asks for: a legal ASCII name, an ASCII space, Unicode
	// without a space, Unicode with a space, and the percent character that a
	// client would use to encode the others.
	cases := []struct {
		name     string
		resource string
		accepted bool
	}{
		{name: "ascii legal", resource: "external-openai-1", accepted: true},
		{name: "ascii legal with dots and underscores", resource: "ext.open_ai-1", accepted: true},
		{name: "ascii space", resource: "external endpoint", accepted: false},
		{name: "leading space", resource: " external", accepted: false},
		{name: "trailing space", resource: "external ", accepted: false},
		{name: "unicode without space", resource: "ëndpoint", accepted: false},
		{name: "unicode with space", resource: "ëndpoint spacer-2ea258e575", accepted: false},
		{name: "percent character", resource: "external%20endpoint", accepted: false},
		{name: "percent encoded unicode", resource: "%C3%ABndpoint", accepted: false},
		{name: "uppercase", resource: "External", accepted: false},
		{name: "slash", resource: "external/endpoint", accepted: false},
		{name: "question mark", resource: "external?x=1", accepted: false},
		{name: "leading hyphen", resource: "-external", accepted: false},
		{name: "empty", resource: "", accepted: false},
		{name: "too long", resource: strings.Repeat("a", 64), accepted: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"api_version": "v1",
				"kind":        "ExternalEndpoint",
				"metadata":    map[string]any{"workspace": "default", "name": tc.resource},
			})
			require.NoError(t, err)

			recorder, reached, seenBody := runExternalEndpointValidation(t, http.MethodPost, string(body))

			if tc.accepted {
				assert.True(t, reached)
				assert.JSONEq(t, string(body), seenBody, "the proxy behind the middleware must still see the body")

				return
			}

			assertExternalEndpointNameRejected(t, recorder, reached)
		})
	}
}

func TestValidateExternalEndpointCreateRequiresName(t *testing.T) {
	t.Run("metadata without a name", func(t *testing.T) {
		recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPost,
			`{"api_version":"v1","metadata":{"workspace":"default"}}`)

		assertExternalEndpointNameRejected(t, recorder, reached)
	})

	t.Run("no metadata at all", func(t *testing.T) {
		recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPost, `{"api_version":"v1"}`)

		assertExternalEndpointNameRejected(t, recorder, reached)
	})
}

func TestValidateExternalEndpointCreateBulk(t *testing.T) {
	t.Run("rejects an array where any name is illegal", func(t *testing.T) {
		recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPost,
			`[{"metadata":{"name":"legal-one"}},{"metadata":{"name":"ëndpoint spacer"}}]`)

		assertExternalEndpointNameRejected(t, recorder, reached)
	})

	t.Run("accepts an array of legal names", func(t *testing.T) {
		_, reached, _ := runExternalEndpointValidation(t, http.MethodPost,
			`[{"metadata":{"name":"legal-one"}},{"metadata":{"name":"legal-two"}}]`)

		assert.True(t, reached)
	})
}

func TestValidateExternalEndpointPatch(t *testing.T) {
	t.Run("rejects a rename to an illegal name", func(t *testing.T) {
		recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPatch,
			`{"metadata":{"name":"ëndpoint spacer-2ea258e575"}}`)

		assertExternalEndpointNameRejected(t, recorder, reached)
	})

	t.Run("allows a patch that does not touch the name", func(t *testing.T) {
		_, reached, _ := runExternalEndpointValidation(t, http.MethodPatch,
			`{"spec":{"timeout":30},"metadata":{"display_name":"Ëndpoint Rëname"}}`)

		assert.True(t, reached)
	})

	t.Run("allows a patch carrying no metadata", func(t *testing.T) {
		_, reached, _ := runExternalEndpointValidation(t, http.MethodPatch, `{"spec":{"timeout":30}}`)

		assert.True(t, reached)
	})

	t.Run("rejects an explicit null name", func(t *testing.T) {
		recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPatch, `{"metadata":{"name":null}}`)

		assertExternalEndpointNameRejected(t, recorder, reached)
	})

	// A resource named before this check existed still has to be deletable.
	t.Run("allows a soft delete regardless of the name it carries", func(t *testing.T) {
		_, reached, _ := runExternalEndpointValidation(t, http.MethodPatch,
			`{"metadata":{"name":"ëndpoint spacer-2ea258e575","deletion_timestamp":"2026-08-25T06:29:27Z"}}`)

		assert.True(t, reached)
	})
}

func TestValidateExternalEndpointPassesThroughOtherRequests(t *testing.T) {
	t.Run("ignores GET", func(t *testing.T) {
		_, reached, _ := runExternalEndpointValidation(t, http.MethodGet, "")

		assert.True(t, reached)
	})

	t.Run("leaves an empty body to postgrest", func(t *testing.T) {
		_, reached, _ := runExternalEndpointValidation(t, http.MethodPost, "")

		assert.True(t, reached)
	})

	t.Run("rejects metadata that is not an object", func(t *testing.T) {
		recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPatch, `{"metadata": 5}`)

		assertExternalEndpointPayloadRejected(t, recorder, reached)
	})

	t.Run("rejects a name that is not a string", func(t *testing.T) {
		recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPost, `{"metadata":{"name": 5}}`)

		assertExternalEndpointPayloadRejected(t, recorder, reached)
	})

	t.Run("rejects an array that is not an array of objects", func(t *testing.T) {
		recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPost, `["legal-one"]`)

		assertExternalEndpointPayloadRejected(t, recorder, reached)
	})

	t.Run("rejects a body that is not an object", func(t *testing.T) {
		recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPost, `"not-an-object"`)

		assertExternalEndpointPayloadRejected(t, recorder, reached)
	})
}

func decodeExternalEndpointRejection(t *testing.T, recorder *httptest.ResponseRecorder, reached bool) validationError {
	t.Helper()

	assert.False(t, reached, "request must not reach the storage proxy")
	assert.Equal(t, http.StatusBadRequest, recorder.Code)

	var payload validationError
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))

	return payload
}

func TestValidateExternalEndpointUpstreamURL(t *testing.T) {
	accepted := []string{
		"https://api.openai.com/v1",
		"http://10.0.0.1:8000/v1",
		"https://example.com",
	}
	for _, raw := range accepted {
		t.Run("accepts "+raw, func(t *testing.T) {
			body := `{"metadata":{"name":"ee"},"spec":{"upstreams":[{"upstream":{"url":"` + raw + `"},"model_mapping":{}}]}}`
			recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPost, body)
			assert.True(t, reached, recorder.Body.String())
		})
	}

	rejected := map[string]string{
		"missing scheme":     "api.openai.com/v1",
		"unsupported scheme": "ftp://user:s3cr3t@files.example.com/v1",
		"missing host":       "https:///v1",
		"empty":              "",
		"bad port":           "https://user:s3cr3t@example.com:abc/v1",
		"port above range":   "https://user:s3cr3t@example.com:65536/v1",
		"unparsable":         "http://user:s3cr3t@exa mple.com/%zz",
	}
	for name, raw := range rejected {
		t.Run("rejects "+name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"metadata": map[string]any{"name": "ee"},
				"spec": map[string]any{"upstreams": []any{
					map[string]any{"upstream": map[string]any{"url": "https://ok.example.com/v1"}},
					map[string]any{"upstream": map[string]any{"url": raw}},
				}},
			})
			require.NoError(t, err)

			recorder, reached, _ := runExternalEndpointValidation(t, http.MethodPost, string(body))
			payload := decodeExternalEndpointRejection(t, recorder, reached)

			assert.Equal(t, externalEndpointInvalidURLCode, payload.Code)
			assert.Contains(t, payload.Hint, "spec.upstreams[1].upstream.url")
			assert.NotContains(t, recorder.Body.String(), "s3cr3t")

			if raw != "" {
				assert.NotContains(t, recorder.Body.String(), raw)
			}
		})
	}

	cases := []struct {
		name     string
		method   string
		body     string
		accepted bool
	}{
		{
			name: "patch carrying a bad url is rejected", method: http.MethodPatch,
			body: `{"spec":{"upstreams":[{"upstream":{"url":"not-a-url"}}]}}`,
		},
		{
			name: "soft delete skips spec checks", method: http.MethodPatch, accepted: true,
			body: `{"metadata":{"deletion_timestamp":"2026-01-01T00:00:00Z"},"spec":{"timeout":0,"upstreams":[{"upstream":{"url":"bad"}}]}}`,
		},
		{
			name: "patch without spec is not checked", method: http.MethodPatch, accepted: true,
			body: `{"metadata":{"display_name":"x"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder, reached, _ := runExternalEndpointValidation(t, tc.method, tc.body)
			if tc.accepted {
				assert.True(t, reached, recorder.Body.String())

				return
			}

			payload := decodeExternalEndpointRejection(t, recorder, reached)
			assert.Equal(t, externalEndpointInvalidURLCode, payload.Code)
		})
	}
}

func TestValidateExternalEndpointTimeout(t *testing.T) {
	for _, timeout := range []string{"null", "1", "300000", "2147483646"} {
		t.Run("accepts "+timeout, func(t *testing.T) {
			for _, method := range []string{http.MethodPost, http.MethodPatch} {
				recorder, reached, _ := runExternalEndpointValidation(t, method,
					`{"metadata":{"name":"ee"},"spec":{"timeout":`+timeout+`}}`)
				assert.True(t, reached, recorder.Body.String())
			}
		})
	}

	t.Run("accepts omitted timeout", func(t *testing.T) {
		_, reached, _ := runExternalEndpointValidation(t, http.MethodPost, `{"metadata":{"name":"ee"},"spec":{"upstreams":[]}}`)
		assert.True(t, reached)
	})

	for _, timeout := range []string{"0", "-1", "2147483647", "2147483648", "99999999999999999999", "1.5", "1e3", `"300000"`, "true"} {
		t.Run("rejects "+timeout, func(t *testing.T) {
			for _, method := range []string{http.MethodPost, http.MethodPatch} {
				recorder, reached, _ := runExternalEndpointValidation(t, method,
					`{"metadata":{"name":"ee"},"spec":{"timeout":`+timeout+`}}`)
				payload := decodeExternalEndpointRejection(t, recorder, reached)
				assert.Equal(t, externalEndpointInvalidTimeoutCode, payload.Code)
				assert.Contains(t, payload.Hint, "spec.timeout")
			}
		})
	}
}

// callerPostgrest stands in for PostgREST with the caller's row-level security
// already applied: it returns only the rows the caller may see, whatever the
// filters say, and records each lookup.
type callerPostgrest struct {
	endpoints []v1.Endpoint
	owners    []v1.ExternalEndpoint
	// status makes every lookup answer with this status when non-zero.
	status int

	lookups []string
	auths   []string
}

func (f *callerPostgrest) serve(t *testing.T) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.lookups = append(f.lookups, r.URL.Path+"?"+r.URL.Query().Encode())
		f.auths = append(f.auths, r.Header.Get("Authorization"))

		if f.status != 0 {
			w.WriteHeader(f.status)

			return
		}

		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/endpoints":
			_ = json.NewEncoder(w).Encode(f.endpoints)
		case "/external_endpoints":
			_ = json.NewEncoder(w).Encode(f.owners)
		default:
			t.Errorf("unexpected lookup %s", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	return server.URL
}

func TestValidateExternalEndpointRef(t *testing.T) {
	live := v1.Endpoint{Metadata: &v1.Metadata{Name: "qwen", Workspace: "team-a"}}
	deleted := v1.Endpoint{Metadata: &v1.Metadata{Name: "qwen", Workspace: "team-a", DeletionTimestamp: "2026-01-01T00:00:00Z"}}
	owner := v1.ExternalEndpoint{ID: 7, Metadata: &v1.Metadata{Name: "ee", Workspace: "team-a"}}
	storedRef := "qwen"
	holder := owner
	holder.Spec = &v1.ExternalEndpointSpec{Upstreams: []v1.ExternalEndpointUpstreamEntry{{EndpointRef: &storedRef}}}
	other := v1.ExternalEndpoint{ID: 8, Metadata: &v1.Metadata{Name: "ee-2", Workspace: "team-a"}}

	createBody := `{"metadata":{"name":"ee","workspace":"team-a"},"spec":{"upstreams":[{"endpoint_ref":"qwen","model_mapping":{}}]}}`
	patchBody := `{"spec":{"upstreams":[{"endpoint_ref":"qwen"}]}}`

	cases := []struct {
		name   string
		method string
		query  string
		body   string
		stub   callerPostgrest
		// wantLookups is the number of PostgREST reads; the last is the endpoint lookup.
		wantLookups int
		// wantStatus is 0 when the request must reach the proxy.
		wantStatus int
		wantCode   string
		wantHint   []string
	}{
		{
			name: "create accepts a visible endpoint", method: http.MethodPost, body: createBody,
			stub: callerPostgrest{endpoints: []v1.Endpoint{live}}, wantLookups: 1,
		},
		{
			name: "create rejects an endpoint the caller cannot see", method: http.MethodPost, body: createBody,
			wantLookups: 1,
			wantStatus:  http.StatusBadRequest, wantCode: externalEndpointRefNotFoundCode,
			wantHint: []string{"spec.upstreams[0].endpoint_ref", "team-a/qwen"},
		},
		{
			name: "create rejects a soft-deleted endpoint", method: http.MethodPost, body: createBody,
			stub: callerPostgrest{endpoints: []v1.Endpoint{deleted}}, wantLookups: 1,
			wantStatus: http.StatusBadRequest, wantCode: externalEndpointRefNotFoundCode,
		},
		{
			name: "create without workspace uses the default workspace", method: http.MethodPost,
			body: `{"metadata":{"name":"ee"},"spec":{"upstreams":[{"endpoint_ref":"qwen"}]}}`,
			stub: callerPostgrest{endpoints: []v1.Endpoint{live}}, wantLookups: 1,
		},
		{
			name: "empty endpoint_ref is rejected without a lookup", method: http.MethodPost,
			body:       `{"metadata":{"name":"ee"},"spec":{"upstreams":[{"endpoint_ref":""}]}}`,
			wantStatus: http.StatusBadRequest, wantCode: externalEndpointRefNotFoundCode,
		},
		{
			name: "a repeated ref is looked up once", method: http.MethodPost,
			body: `{"metadata":{"name":"ee","workspace":"team-a"},"spec":{"upstreams":[{"endpoint_ref":"qwen"},{"endpoint_ref":"qwen"}]}}`,
			stub: callerPostgrest{endpoints: []v1.Endpoint{live}}, wantLookups: 1,
		},
		{
			name: "lookup failure is not an accepted ref", method: http.MethodPost, body: createBody,
			stub: callerPostgrest{status: http.StatusServiceUnavailable}, wantLookups: 1,
			wantStatus: http.StatusBadGateway, wantCode: targetLookupFailedCode,
		},
		{
			name: "expired caller token is reported as is", method: http.MethodPost, body: createBody,
			stub: callerPostgrest{status: http.StatusUnauthorized}, wantLookups: 1,
			wantStatus: http.StatusUnauthorized, wantCode: targetLookupFailedCode,
		},
		{
			name: "patch resolves the workspace from the rows the caller sees", method: http.MethodPatch, query: "id=eq.7", body: patchBody,
			stub:        callerPostgrest{owners: []v1.ExternalEndpoint{owner}},
			wantLookups: 2,
			wantStatus:  http.StatusBadRequest, wantCode: externalEndpointRefNotFoundCode,
			wantHint: []string{"team-a/qwen"},
		},
		{
			name: "patch with an existing endpoint passes", method: http.MethodPatch, query: "id=eq.7", body: patchBody,
			stub:        callerPostgrest{owners: []v1.ExternalEndpoint{owner}, endpoints: []v1.Endpoint{live}},
			wantLookups: 2,
		},
		{
			name: "patch target hidden from the caller is not considered", method: http.MethodPatch, query: "id=eq.7", body: patchBody,
			stub: callerPostgrest{endpoints: []v1.Endpoint{live}}, wantLookups: 1,
		},
		{
			name: "patch target lookup failure is surfaced", method: http.MethodPatch, query: "id=eq.7", body: patchBody,
			stub: callerPostgrest{status: http.StatusInternalServerError}, wantLookups: 1,
			wantStatus: http.StatusBadGateway, wantCode: targetLookupFailedCode,
		},
		{
			name: "patch with endpoint_ref but no row filter is rejected", method: http.MethodPatch, body: patchBody,
			wantStatus: http.StatusBadRequest, wantCode: externalEndpointInvalidPayloadCode,
		},
		{
			name: "patch keeps a stored ref whose endpoint was deleted", method: http.MethodPatch, query: "id=eq.7", body: patchBody,
			stub: callerPostgrest{owners: []v1.ExternalEndpoint{holder}}, wantLookups: 1,
		},
		{
			name: "patch naming the workspace keeps a stored ref", method: http.MethodPatch, query: "id=eq.7",
			body: `{"metadata":{"name":"ee","workspace":"team-a"},"spec":{"upstreams":[{"endpoint_ref":"qwen"}]}}`,
			stub: callerPostgrest{owners: []v1.ExternalEndpoint{holder}}, wantLookups: 1,
		},
		{
			name: "patch checks a ref the row does not store yet", method: http.MethodPatch, query: "id=eq.7",
			body:        `{"spec":{"upstreams":[{"endpoint_ref":"qwen"},{"endpoint_ref":"llama"}]}}`,
			stub:        callerPostgrest{owners: []v1.ExternalEndpoint{holder}},
			wantLookups: 2,
			wantStatus:  http.StatusBadRequest, wantCode: externalEndpointRefNotFoundCode,
			wantHint: []string{"spec.upstreams[1].endpoint_ref", "team-a/llama"},
		},
		{
			name: "patch moving the row to another workspace checks its stored refs there", method: http.MethodPatch, query: "id=eq.7",
			body:        `{"metadata":{"name":"ee","workspace":"team-b"},"spec":{"upstreams":[{"endpoint_ref":"qwen"}]}}`,
			stub:        callerPostgrest{owners: []v1.ExternalEndpoint{holder}},
			wantLookups: 2,
			wantStatus:  http.StatusBadRequest, wantCode: externalEndpointRefNotFoundCode,
			wantHint: []string{"team-b/qwen"},
		},
		{
			name: "patch checks a ref only some of its rows store", method: http.MethodPatch, query: "id=in.(7,8)", body: patchBody,
			stub:        callerPostgrest{owners: []v1.ExternalEndpoint{holder, other}},
			wantLookups: 2,
			wantStatus:  http.StatusBadRequest, wantCode: externalEndpointRefNotFoundCode,
		},
		{
			name: "patch naming the workspace without a row filter checks every ref", method: http.MethodPatch,
			body:        `{"metadata":{"name":"ee","workspace":"team-a"},"spec":{"upstreams":[{"endpoint_ref":"qwen"}]}}`,
			wantLookups: 1,
			wantStatus:  http.StatusBadRequest, wantCode: externalEndpointRefNotFoundCode,
		},
		{
			name: "patch with only url upstreams does no lookup", method: http.MethodPatch, query: "id=eq.7",
			body: `{"spec":{"upstreams":[{"upstream":{"url":"https://api.example.com/v1"}}]}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			storageURL := tc.stub.serve(t)

			recorder, reached, _ := runExternalEndpointValidationWith(t, storageURL, tc.method, tc.query, tc.body)

			assert.Len(t, tc.stub.lookups, tc.wantLookups)

			for _, auth := range tc.stub.auths {
				assert.Equal(t, "Bearer "+sessionJWT, auth, "lookups must use the caller's credentials")
			}

			if tc.wantStatus == 0 {
				assert.True(t, reached, recorder.Body.String())

				return
			}

			assert.False(t, reached, "request must not reach the storage proxy")
			assert.Equal(t, tc.wantStatus, recorder.Code)

			var payload validationError
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Equal(t, tc.wantCode, payload.Code)

			for _, hint := range tc.wantHint {
				assert.Contains(t, payload.Hint, hint)
			}
		})
	}
}

func TestValidateExternalEndpointRefLookupQueries(t *testing.T) {
	stub := callerPostgrest{
		owners:    []v1.ExternalEndpoint{{ID: 7, Metadata: &v1.Metadata{Name: "ee", Workspace: "team-a"}}},
		endpoints: []v1.Endpoint{{Metadata: &v1.Metadata{Name: "qwen", Workspace: "team-a"}}},
	}

	recorder, reached, _ := runExternalEndpointValidationWith(t, stub.serve(t), http.MethodPatch, "id=eq.7",
		`{"spec":{"upstreams":[{"endpoint_ref":"qwen"}]}}`)
	require.True(t, reached, recorder.Body.String())
	require.Len(t, stub.lookups, 2)

	owners, err := url.Parse("http://x" + stub.lookups[0])
	require.NoError(t, err)
	assert.Equal(t, "/external_endpoints", owners.Path)
	assert.Equal(t, "eq.7", owners.Query().Get("id"))
	assert.Equal(t, "metadata,spec", owners.Query().Get("select"))
	assert.False(t, owners.Query().Has("limit"), "every matching target is needed")

	endpoints, err := url.Parse("http://x" + stub.lookups[1])
	require.NoError(t, err)
	assert.Equal(t, "/endpoints", endpoints.Path)
	assert.Equal(t, "eq.qwen", endpoints.Query().Get("metadata->>name"))
	assert.Equal(t, "eq.team-a", endpoints.Query().Get("metadata->>workspace"))
	assert.False(t, endpoints.Query().Has("limit"))
}

func TestValidateExternalEndpointProtocols(t *testing.T) {
	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{"null", true}, {"[]", true}, {`["anthropic.messages","openai.responses"]`, true},
		{`["openai.chat","openai.chat"]`, false}, {`[" openai.chat"]`, false}, {`[""]`, false},
	} {
		body := `{"metadata":{"name":"ee"},"spec":{"upstreams":[{"upstream":{"url":"https://provider","supported_protocols":` + tc.raw + `}}]}}`
		res, reached, _ := runExternalEndpointValidation(t, http.MethodPost, body)
		require.Equal(t, tc.valid, reached, res.Body.String())
		if !tc.valid {
			require.Contains(t, res.Body.String(), "spec.upstreams[0].upstream.supported_protocols")
		}
	}
}

func TestValidateExternalEndpointModelRouteDefaultParameters(t *testing.T) {
	for _, tc := range []struct {
		name      string
		method    string
		body      string
		valid     bool
		wantError string
	}{
		{
			name:   "valid default parameters on patch without upstreams",
			method: http.MethodPatch,
			body:   `{"spec":{"model_routes":[{"model":"gpt-4","targets":[{"upstream":"p1","upstream_model":"gpt-4"}],"default_parameters":{"temperature":0.7,"reasoning_effort":"medium"}}]}}`,
			valid:  true,
		},
		{
			name:   "empty object clears defaults",
			method: http.MethodPost,
			body:   `{"metadata":{"name":"ee"},"spec":{"model_routes":[{"model":"gpt-4","targets":[{"upstream":"p1","upstream_model":"gpt-4"}],"default_parameters":{}}]}}`,
			valid:  true,
		},
		{
			name:      "reserved key rejected",
			method:    http.MethodPost,
			body:      `{"metadata":{"name":"ee"},"spec":{"model_routes":[{"model":"gpt-4","targets":[{"upstream":"p1","upstream_model":"gpt-4"}],"default_parameters":{"stream":true}}]}}`,
			valid:     false,
			wantError: "spec.model_routes[0].default_parameters",
		},
		{
			name:      "non-object default_parameters rejected",
			method:    http.MethodPatch,
			body:      `{"spec":{"model_routes":[{"model":"gpt-4","targets":[{"upstream":"p1","upstream_model":"gpt-4"}],"default_parameters":[1,2]}]}}`,
			valid:     false,
			wantError: "default_parameters",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, reached, _ := runExternalEndpointValidation(t, tc.method, tc.body)
			require.Equal(t, tc.valid, reached, res.Body.String())
			if !tc.valid {
				require.Contains(t, res.Body.String(), tc.wantError)
			}
		})
	}
}
