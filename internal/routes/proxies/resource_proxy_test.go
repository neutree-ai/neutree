package proxies

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/utils/request"
	"github.com/neutree-ai/neutree/pkg/storage"
)

func Test_filterObject(t *testing.T) {
	t.Run("exclude top-level field", func(t *testing.T) {
		obj := map[string]interface{}{
			"id":   "123",
			"name": "test",
		}
		excludeFields := map[string]struct{}{
			"name": {},
		}

		result := filterObject(obj, excludeFields, "")

		assert.Equal(t, map[string]interface{}{
			"id": "123",
		}, result)
	})

	t.Run("exclude nested field", func(t *testing.T) {
		obj := map[string]interface{}{
			"id": "123",
			"status": map[string]interface{}{
				"phase":    "Active",
				"sk_value": "secret123",
			},
		}
		excludeFields := map[string]struct{}{
			"status.sk_value": {},
		}

		result := filterObject(obj, excludeFields, "")

		assert.Equal(t, map[string]interface{}{
			"id": "123",
			"status": map[string]interface{}{
				"phase": "Active",
			},
		}, result)
	})

	t.Run("exclude multiple fields", func(t *testing.T) {
		obj := map[string]interface{}{
			"id": "123",
			"status": map[string]interface{}{
				"phase":    "Active",
				"sk_value": "secret123",
			},
			"metadata": map[string]interface{}{
				"name":   "test",
				"secret": "hidden",
			},
		}
		excludeFields := map[string]struct{}{
			"status.sk_value": {},
			"metadata.secret": {},
		}

		result := filterObject(obj, excludeFields, "")

		assert.Equal(t, map[string]interface{}{
			"id": "123",
			"status": map[string]interface{}{
				"phase": "Active",
			},
			"metadata": map[string]interface{}{
				"name": "test",
			},
		}, result)
	})

	t.Run("preserve non-matching fields", func(t *testing.T) {
		obj := map[string]interface{}{
			"id":   "123",
			"name": "test",
			"status": map[string]interface{}{
				"phase":    "Active",
				"sk_value": "secret123",
				"usage":    int64(100),
			},
		}
		excludeFields := map[string]struct{}{
			"status.sk_value": {},
		}

		result := filterObject(obj, excludeFields, "")

		assert.Equal(t, map[string]interface{}{
			"id":   "123",
			"name": "test",
			"status": map[string]interface{}{
				"phase": "Active",
				"usage": int64(100),
			},
		}, result)
	})

	t.Run("filter objects in array", func(t *testing.T) {
		obj := map[string]interface{}{
			"items": []interface{}{
				map[string]interface{}{
					"id": "1",
					"status": map[string]interface{}{
						"phase":    "Active",
						"sk_value": "secret1",
					},
				},
				map[string]interface{}{
					"id": "2",
					"status": map[string]interface{}{
						"phase":    "Pending",
						"sk_value": "secret2",
					},
				},
			},
		}
		excludeFields := map[string]struct{}{
			"items.status.sk_value": {},
		}

		result := filterObject(obj, excludeFields, "")

		expected := map[string]interface{}{
			"items": []interface{}{
				map[string]interface{}{
					"id": "1",
					"status": map[string]interface{}{
						"phase": "Active",
					},
				},
				map[string]interface{}{
					"id": "2",
					"status": map[string]interface{}{
						"phase": "Pending",
					},
				},
			},
		}
		assert.Equal(t, expected, result)
	})
}

func Test_filterJSONFields(t *testing.T) {
	t.Run("input is object", func(t *testing.T) {
		data := map[string]interface{}{
			"id": "123",
			"status": map[string]interface{}{
				"phase":    "Active",
				"sk_value": "secret",
			},
		}
		excludeFields := map[string]struct{}{
			"status.sk_value": {},
		}

		result := filterJSONFields(data, excludeFields)

		assert.Equal(t, map[string]interface{}{
			"id": "123",
			"status": map[string]interface{}{
				"phase": "Active",
			},
		}, result)
	})

	t.Run("input is array", func(t *testing.T) {
		data := []interface{}{
			map[string]interface{}{
				"id": "1",
				"status": map[string]interface{}{
					"phase":    "Active",
					"sk_value": "secret1",
				},
			},
			map[string]interface{}{
				"id": "2",
				"status": map[string]interface{}{
					"phase":    "Pending",
					"sk_value": "secret2",
				},
			},
		}
		excludeFields := map[string]struct{}{
			"status.sk_value": {},
		}

		result := filterJSONFields(data, excludeFields)

		expected := []interface{}{
			map[string]interface{}{
				"id": "1",
				"status": map[string]interface{}{
					"phase": "Active",
				},
			},
			map[string]interface{}{
				"id": "2",
				"status": map[string]interface{}{
					"phase": "Pending",
				},
			},
		}
		assert.Equal(t, expected, result)
	})

	t.Run("input is primitive type", func(t *testing.T) {
		data := "simple string"
		excludeFields := map[string]struct{}{
			"any.field": {},
		}

		result := filterJSONFields(data, excludeFields)

		assert.Equal(t, "simple string", result)
	})

	t.Run("empty excludeFields returns original data", func(t *testing.T) {
		data := map[string]interface{}{
			"id": "123",
			"status": map[string]interface{}{
				"sk_value": "should-keep",
			},
		}
		excludeFields := map[string]struct{}{}

		result := filterJSONFields(data, excludeFields)

		assert.Equal(t, data, result)
	})
}

func Test_filterResponseBody(t *testing.T) {
	t.Run("filter normal JSON response", func(t *testing.T) {
		jsonBody := `{"id":"123","status":{"phase":"Active","sk_value":"secret"}}`
		body := io.NopCloser(strings.NewReader(jsonBody))
		excludeFields := map[string]struct{}{
			"status.sk_value": {},
		}

		result, err := filterResponseBody(body, excludeFields)

		require.NoError(t, err)
		assert.JSONEq(t, `{"id":"123","status":{"phase":"Active"}}`, string(result))
	})

	t.Run("empty response body", func(t *testing.T) {
		body := io.NopCloser(strings.NewReader(""))
		excludeFields := map[string]struct{}{
			"status.sk_value": {},
		}

		result, err := filterResponseBody(body, excludeFields)

		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("invalid JSON returns error", func(t *testing.T) {
		jsonBody := `{"id":"123", invalid json}`
		body := io.NopCloser(strings.NewReader(jsonBody))
		excludeFields := map[string]struct{}{
			"status.sk_value": {},
		}

		result, err := filterResponseBody(body, excludeFields)

		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "failed to unmarshal response body")
	})
}

func Test_extractStructTagConfig_excludeFields(t *testing.T) {
	t.Run("extract single field with api tag", func(t *testing.T) {
		type TestStatus struct {
			Phase   string `json:"phase"`
			Secret  string `json:"secret" api:"-"`
			Message string `json:"message"`
		}

		type TestObject struct {
			ID     string     `json:"id"`
			Status TestStatus `json:"status"`
		}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		expected := map[string]struct{}{
			"status.secret": {},
		}
		assert.Equal(t, expected, result.excludeFields)
	})

	t.Run("extract multiple fields with api tag", func(t *testing.T) {
		type TestMetadata struct {
			Name   string `json:"name"`
			Secret string `json:"secret" api:"-"`
		}

		type TestStatus struct {
			Phase   string `json:"phase"`
			SKValue string `json:"sk_value" api:"-"`
		}

		type TestObject struct {
			ID       string       `json:"id"`
			Metadata TestMetadata `json:"metadata"`
			Status   TestStatus   `json:"status"`
		}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		expected := map[string]struct{}{
			"metadata.secret": {},
			"status.sk_value": {},
		}
		assert.Equal(t, expected, result.excludeFields)
	})

	t.Run("handle pointer types", func(t *testing.T) {
		type TestStatus struct {
			Phase  string `json:"phase"`
			Secret string `json:"secret" api:"-"`
		}

		type TestObject struct {
			ID     string      `json:"id"`
			Status *TestStatus `json:"status"`
		}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		expected := map[string]struct{}{
			"status.secret": {},
		}
		assert.Equal(t, expected, result.excludeFields)
	})

	t.Run("no api tag returns empty map", func(t *testing.T) {
		type TestObject struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		assert.Empty(t, result.excludeFields)
	})

	t.Run("ignore fields with json:-", func(t *testing.T) {
		type TestObject struct {
			ID       string `json:"id"`
			Internal string `json:"-"`
			Secret   string `json:"secret" api:"-"`
		}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		expected := map[string]struct{}{
			"secret": {},
		}
		assert.Equal(t, expected, result.excludeFields)
	})

	t.Run("ignore unexported fields", func(t *testing.T) {
		type TestObject struct {
			ID     string `json:"id"`
			secret string `api:"-"` // unexported, no json tag to avoid go vet error
		}
		obj := TestObject{secret: "hidden"}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		assert.Equal(t, "hidden", obj.secret)
		assert.Empty(t, result.excludeFields)
	})

	t.Run("handle json tag with omitempty", func(t *testing.T) {
		type TestStatus struct {
			Phase  string `json:"phase,omitempty"`
			Secret string `json:"secret,omitempty" api:"-"`
		}

		type TestObject struct {
			ID     string     `json:"id"`
			Status TestStatus `json:"status"`
		}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		expected := map[string]struct{}{
			"status.secret": {},
		}
		assert.Equal(t, expected, result.excludeFields)
	})

	t.Run("extract fields from slice element type", func(t *testing.T) {
		type Auth struct {
			Type       string `json:"type"`
			Credential string `json:"credential" api:"-"`
		}

		type UpstreamEntry struct {
			URL  string `json:"url"`
			Auth *Auth  `json:"auth"`
		}

		type TestObject struct {
			ID        string          `json:"id"`
			Upstreams []UpstreamEntry `json:"upstreams" mergekey:"url"`
		}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		expected := map[string]struct{}{
			"upstreams.auth.credential": {},
		}
		assert.Equal(t, expected, result.excludeFields)
	})

	t.Run("extract fields from pointer slice element type", func(t *testing.T) {
		type Inner struct {
			Name   string `json:"name"`
			Secret string `json:"secret" api:"-"`
		}

		type TestObject struct {
			Items []*Inner `json:"items" mergekey:"name"`
		}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		expected := map[string]struct{}{
			"items.secret": {},
		}
		assert.Equal(t, expected, result.excludeFields)
	})

	t.Run("deeply nested structs", func(t *testing.T) {
		type Level3 struct {
			DeepSecret string `json:"deep_secret" api:"-"`
		}

		type Level2 struct {
			L3 Level3 `json:"l3"`
		}

		type Level1 struct {
			L2 Level2 `json:"l2"`
		}

		type TestObject struct {
			ID string `json:"id"`
			L1 Level1 `json:"l1"`
		}

		result := extractStructTagConfig(reflect.TypeOf(TestObject{}))

		expected := map[string]struct{}{
			"l1.l2.l3.deep_secret": {},
		}
		assert.Equal(t, expected, result.excludeFields)
	})
}

func Test_extractTopLevelJSONFields(t *testing.T) {
	type testObject struct {
		ID       string `json:"id"`
		Name     string `json:"name,omitempty"`
		Ignored  string `json:"-"`
		NoTag    string
		internal string
	}
	obj := testObject{internal: "hidden"}
	assert.Equal(t, "hidden", obj.internal)

	cases := []struct {
		name     string
		input    reflect.Type
		expected []string
	}{
		{
			name:  "extract endpoint writable table columns from API struct",
			input: reflect.TypeOf(v1.Endpoint{}),
			expected: []string{
				"id",
				"api_version",
				"kind",
				"metadata",
				"spec",
				"status",
			},
		},
		{
			name:     "ignore json dash empty and unexported fields",
			input:    reflect.TypeOf(testObject{}),
			expected: []string{"id", "name"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := extractTopLevelJSONFields(tc.input)

			assert.Equal(t, tc.expected, fields)
			assert.NotContains(t, fields, "status_sort_priority")
		})
	}
}

func TestCreateStructProxyHandlerFiltersUnknownTopLevelFieldsAndInfersColumns(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/endpoints", r.URL.Path)
		assert.Equal(t, http.MethodPatch, r.Method)
		assert.NotContains(t, r.URL.Query(), "columns")
		assert.Equal(t, "*", r.URL.Query().Get("select"))

		var payload map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		assert.Contains(t, payload, "spec")
		assert.Contains(t, payload, "status")
		assert.NotContains(t, payload, "status_sort_priority")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer upstream.Close()

	router := gin.New()
	handler := CreateStructProxyHandler[v1.Endpoint](router, &Dependencies{
		StorageAccessURL: upstream.URL,
	}, storage.ENDPOINT_TABLE)
	router.PATCH("/api/v1/endpoints", handler)

	body := strings.NewReader(`{"id":118,"api_version":"v1","kind":"Endpoint","metadata":{"name":"sshgpu","workspace":"default"},"spec":{"replicas":{"num":0}},"status":{"phase":"Running"},"status_sort_priority":1}`)
	req := httptest.NewRequest(
		http.MethodPatch,
		`/api/v1/endpoints?metadata->>name=eq.sshgpu&metadata->>workspace=eq.default&select=*`,
		body,
	)
	req.Header.Set("Content-Type", "application/json")

	recorder := newCloseNotifyRecorder()
	router.ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusOK, recorder.ResponseRecorder.Code)
}

func TestCreateStructProxyHandlerMasksClusterCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/clusters", r.URL.Path)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{
				"metadata": {"name": "cluster", "workspace": "default"},
				"spec": {
					"config": {
						"kubernetes_config": {"kubeconfig": "synthetic-kubeconfig"},
						"ssh_config": {"auth": {"ssh_private_key": "synthetic-private-key"}}
					}
				}
			}
		]`))
	}))
	defer upstream.Close()

	router := gin.New()
	router.GET("/api/v1/clusters", CreateStructProxyHandler[v1.Cluster](router, &Dependencies{
		StorageAccessURL: upstream.URL,
	}, storage.CLUSTERS_TABLE))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/clusters?select=*", nil)
	recorder := newCloseNotifyRecorder()
	router.ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusOK, recorder.ResponseRecorder.Code)
	assert.NotContains(t, recorder.Body.String(), "synthetic-kubeconfig")
	assert.NotContains(t, recorder.Body.String(), "synthetic-private-key")
}

func TestExternalEndpointPatchPreservesDefaultPrecision(t *testing.T) {
	const temperature = "0.1234567890123456789"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `[{"spec":{"upstreams":[{"upstream":{"url":"https://example.com"},"auth":{"credential":"secret"}}]}}]`)
			return
		}

		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Contains(t, string(body), `"credential":"secret"`)
		assert.Contains(t, string(body), temperature)
		_, _ = w.Write(body)
	}))
	defer upstream.Close()

	body := `{"spec":{"upstreams":[{"upstream":{"url":"https://example.com"}}],
		"model_routes":[{"model":"m","default_parameters":{"temperature":` + temperature + `}}]}}`
	rec := servePatchAs(RegisterExternalEndpointRoutes, nil, "Bearer "+sessionJWT,
		&Dependencies{StorageAccessURL: upstream.URL}, "/api/v1/external_endpoints?id=eq.1", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "secret")
	assert.Contains(t, rec.Body.String(), temperature)
}

func TestCreateStructProxyHandlerFiltersSoftDeletePayloadAndInfersColumns(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/endpoints", r.URL.Path)
		assert.Equal(t, http.MethodPatch, r.Method)
		assert.NotContains(t, r.URL.Query(), "columns")

		var payload map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		assert.Contains(t, payload, "metadata")
		assert.NotContains(t, payload, "spec")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	router := gin.New()
	handler := CreateStructProxyHandler[v1.Endpoint](router, &Dependencies{
		StorageAccessURL: upstream.URL,
	}, storage.ENDPOINT_TABLE)
	router.PATCH("/api/v1/endpoints", handler)

	body := strings.NewReader(`{"metadata":{"name":"sshgpu","workspace":"default","deletion_timestamp":"2026-05-28T07:20:48Z","annotations":{"neutree.ai/force-delete":"true"}}}`)
	req := httptest.NewRequest(
		http.MethodPatch,
		`/api/v1/endpoints?id=eq.118`,
		body,
	)
	req.Header.Set("Content-Type", "application/json")

	recorder := newCloseNotifyRecorder()
	router.ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusNoContent, recorder.ResponseRecorder.Code)
}

func TestCreateStructProxyHandlerSkipsBackfillForSoftDeleteOnMaskedResource(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/image_registries", r.URL.Path)
		assert.Equal(t, http.MethodPatch, r.Method)

		var payload map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		assert.Contains(t, payload, "metadata")
		assert.NotContains(t, payload, "spec")
		assert.NotContains(t, payload, "status")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	router := gin.New()
	handler := CreateStructProxyHandler[v1.ImageRegistry](router, &Dependencies{
		StorageAccessURL: upstream.URL,
	}, storage.IMAGE_REGISTRY_TABLE)
	router.PATCH("/api/v1/image_registries", handler)

	body := strings.NewReader(`{"metadata":{"name":"registry","workspace":"default","deletion_timestamp":"2026-05-28T07:20:48Z"}}`)
	req := httptest.NewRequest(
		http.MethodPatch,
		`/api/v1/image_registries?id=eq.118`,
		body,
	)
	req.Header.Set("Content-Type", "application/json")

	recorder := newCloseNotifyRecorder()
	router.ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusNoContent, recorder.ResponseRecorder.Code)
}

func TestCreateStructProxyHandlerDoesNotApplyWriteColumnsToPost(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/image_registries", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.NotContains(t, r.URL.Query(), "columns")

		var payload map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		assert.NotContains(t, payload, "id")

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer upstream.Close()

	router := gin.New()
	handler := CreateStructProxyHandler[v1.ImageRegistry](router, &Dependencies{
		StorageAccessURL: upstream.URL,
	}, storage.IMAGE_REGISTRY_TABLE)
	router.POST("/api/v1/image_registries", handler)

	body := strings.NewReader(`{"api_version":"v1","kind":"ImageRegistry","metadata":{"name":"registry","workspace":"default"},"spec":{"url":"https://registry.example.com","repository":"neutree"}}`)
	req := httptest.NewRequest(http.MethodPost, `/api/v1/image_registries`, body)
	req.Header.Set("Content-Type", "application/json")

	recorder := newCloseNotifyRecorder()
	router.ServeHTTP(recorder, req)

	assert.Equal(t, http.StatusCreated, recorder.ResponseRecorder.Code)
}

type closeNotifyRecorder struct {
	*httptest.ResponseRecorder
	closeCh chan bool
}

func newCloseNotifyRecorder() *closeNotifyRecorder {
	return &closeNotifyRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		closeCh:          make(chan bool, 1),
	}
}

func (r *closeNotifyRecorder) CloseNotify() <-chan bool {
	return r.closeCh
}

func Test_mergeExcludedFields(t *testing.T) {
	t.Run("merge missing excluded field", func(t *testing.T) {
		target := map[string]interface{}{
			"id": "123",
			"spec": map[string]interface{}{
				"type": "hugging-face",
				"url":  "https://huggingface.co",
			},
		}
		source := map[string]interface{}{
			"id": "123",
			"spec": map[string]interface{}{
				"type":        "hugging-face",
				"url":         "https://huggingface.co",
				"credentials": "hf_secret_token_123",
			},
		}
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		expected := map[string]interface{}{
			"id": "123",
			"spec": map[string]interface{}{
				"type":        "hugging-face",
				"url":         "https://huggingface.co",
				"credentials": "hf_secret_token_123",
			},
		}
		assert.Equal(t, expected, target)
	})

	t.Run("do not override existing excluded field", func(t *testing.T) {
		target := map[string]interface{}{
			"id": "123",
			"spec": map[string]interface{}{
				"type":        "hugging-face",
				"url":         "https://huggingface.co",
				"credentials": "new_token",
			},
		}
		source := map[string]interface{}{
			"id": "123",
			"spec": map[string]interface{}{
				"type":        "hugging-face",
				"url":         "https://huggingface.co",
				"credentials": "old_token",
			},
		}
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		// Should keep the new_token, not override with old_token
		assert.Equal(t, "new_token", target["spec"].(map[string]interface{})["credentials"])
	})

	t.Run("merge multiple excluded fields", func(t *testing.T) {
		target := map[string]interface{}{
			"id": "123",
			"spec": map[string]interface{}{
				"type": "updated",
			},
			"status": map[string]interface{}{
				"phase": "Active",
			},
		}
		source := map[string]interface{}{
			"id": "123",
			"spec": map[string]interface{}{
				"type":        "hugging-face",
				"credentials": "hf_token",
			},
			"status": map[string]interface{}{
				"phase":    "Active",
				"sk_value": "secret_key",
			},
		}
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
			"status.sk_value":  {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		assert.Equal(t, "hf_token", target["spec"].(map[string]interface{})["credentials"])
		assert.Equal(t, "secret_key", target["status"].(map[string]interface{})["sk_value"])
		assert.Equal(t, "updated", target["spec"].(map[string]interface{})["type"])
	})

	t.Run("handle empty values as missing", func(t *testing.T) {
		for _, tt := range []struct {
			name       string
			credential interface{}
		}{
			{name: "empty string", credential: ""},
			{name: "nil", credential: nil},
		} {
			t.Run(tt.name, func(t *testing.T) {
				target := map[string]interface{}{
					"spec": map[string]interface{}{
						"credentials": tt.credential,
					},
				}
				source := map[string]interface{}{
					"spec": map[string]interface{}{
						"credentials": "should_be_merged",
					},
				}
				excludeFields := map[string]struct{}{
					"spec.credentials": {},
				}

				mergeExcludedFields(target, source, excludeFields, nil)

				assert.Equal(t, "should_be_merged", target["spec"].(map[string]interface{})["credentials"])
			})
		}
	})

	t.Run("merge excluded field inside array elements", func(t *testing.T) {
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					map[string]interface{}{
						"url": "https://api.example.com",
						"auth": map[string]interface{}{
							"type":       "bearer",
							"credential": "",
						},
					},
				},
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					map[string]interface{}{
						"url": "https://api.example.com",
						"auth": map[string]interface{}{
							"type":       "bearer",
							"credential": "sk-secret-token",
						},
					},
				},
			},
		}
		excludeFields := map[string]struct{}{
			"spec.upstreams.auth.credential": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		upstreams := target["spec"].(map[string]interface{})["upstreams"].([]interface{})
		auth := upstreams[0].(map[string]interface{})["auth"].(map[string]interface{})
		assert.Equal(t, "sk-secret-token", auth["credential"])
	})

	t.Run("merge excluded field inside array with multiple elements", func(t *testing.T) {
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					map[string]interface{}{
						"url": "https://api1.example.com",
						"auth": map[string]interface{}{
							"type":       "bearer",
							"credential": "",
						},
					},
					map[string]interface{}{
						"url": "https://api2.example.com",
						"auth": map[string]interface{}{
							"type":       "api_key",
							"credential": "",
						},
					},
				},
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					map[string]interface{}{
						"url": "https://api1.example.com",
						"auth": map[string]interface{}{
							"type":       "bearer",
							"credential": "token-1",
						},
					},
					map[string]interface{}{
						"url": "https://api2.example.com",
						"auth": map[string]interface{}{
							"type":       "api_key",
							"credential": "token-2",
						},
					},
				},
			},
		}
		excludeFields := map[string]struct{}{
			"spec.upstreams.auth.credential": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		upstreams := target["spec"].(map[string]interface{})["upstreams"].([]interface{})
		auth0 := upstreams[0].(map[string]interface{})["auth"].(map[string]interface{})
		auth1 := upstreams[1].(map[string]interface{})["auth"].(map[string]interface{})
		assert.Equal(t, "token-1", auth0["credential"])
		assert.Equal(t, "token-2", auth1["credential"])
	})

	// NEU-592: credential backfill must pair upstreams by identity, not index.
	upstreamMergeKeys := map[string][]string{
		"spec.upstreams": {"upstream.url", "endpoint_ref"},
	}
	upstreamExcludeFields := map[string]struct{}{
		"spec.upstreams.auth.credential": {},
	}
	externalUpstream := func(url, credential string) map[string]interface{} {
		return map[string]interface{}{
			"upstream": map[string]interface{}{"url": url},
			"auth": map[string]interface{}{
				"type":       "bearer",
				"credential": credential,
			},
		}
	}
	upstreamCredential := func(t *testing.T, target map[string]interface{}, index int) string {
		t.Helper()

		upstreams := target["spec"].(map[string]interface{})["upstreams"].([]interface{})
		auth := upstreams[index].(map[string]interface{})["auth"].(map[string]interface{})

		return auth["credential"].(string)
	}

	t.Run("identity merge survives deleting a leading upstream", func(t *testing.T) {
		// Stored EE: [openrouter (no key), dogfood (key)]; the PATCH deletes the
		// openrouter entry. Index pairing would hand dogfood the deleted entry's
		// empty credential; identity pairing must keep dogfood's own key.
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					externalUpstream("https://dogfood.example.com/v1", ""),
				},
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					externalUpstream("https://openrouter.ai/api/v1", ""),
					externalUpstream("https://dogfood.example.com/v1", "sk_dogfood"),
				},
			},
		}

		mergeExcludedFields(target, source, upstreamExcludeFields, upstreamMergeKeys)

		assert.Equal(t, "sk_dogfood", upstreamCredential(t, target, 0))
	})

	t.Run("identity merge survives reordering upstreams", func(t *testing.T) {
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					externalUpstream("https://b.example.com/v1", ""),
					externalUpstream("https://a.example.com/v1", ""),
				},
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					externalUpstream("https://a.example.com/v1", "key-a"),
					externalUpstream("https://b.example.com/v1", "key-b"),
				},
			},
		}

		mergeExcludedFields(target, source, upstreamExcludeFields, upstreamMergeKeys)

		assert.Equal(t, "key-b", upstreamCredential(t, target, 0))
		assert.Equal(t, "key-a", upstreamCredential(t, target, 1))
	})

	t.Run("identity merge does not backfill a new upstream", func(t *testing.T) {
		// A brand-new URL has no stored credential; it must stay empty instead of
		// inheriting another entry's key.
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					externalUpstream("https://new.example.com/v1", ""),
				},
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					externalUpstream("https://old.example.com/v1", "old-key"),
				},
			},
		}

		mergeExcludedFields(target, source, upstreamExcludeFields, upstreamMergeKeys)

		assert.Equal(t, "", upstreamCredential(t, target, 0))
	})

	t.Run("identity merge matches endpoint_ref entries and keeps explicit credentials", func(t *testing.T) {
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					map[string]interface{}{"endpoint_ref": "qwen3-local"},
					externalUpstream("https://a.example.com/v1", "user-typed-new-key"),
				},
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					externalUpstream("https://a.example.com/v1", "stored-key"),
					map[string]interface{}{"endpoint_ref": "qwen3-local"},
				},
			},
		}

		mergeExcludedFields(target, source, upstreamExcludeFields, upstreamMergeKeys)

		// The user-provided replacement key must win over the stored one.
		assert.Equal(t, "user-typed-new-key", upstreamCredential(t, target, 1))
	})

	t.Run("identity merge pairs duplicate identities in order", func(t *testing.T) {
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					externalUpstream("https://dup.example.com/v1", ""),
					externalUpstream("https://dup.example.com/v1", ""),
				},
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"upstreams": []interface{}{
					externalUpstream("https://dup.example.com/v1", "first"),
					externalUpstream("https://dup.example.com/v1", "second"),
				},
			},
		}

		mergeExcludedFields(target, source, upstreamExcludeFields, upstreamMergeKeys)

		assert.Equal(t, "first", upstreamCredential(t, target, 0))
		assert.Equal(t, "second", upstreamCredential(t, target, 1))
	})

	for _, tc := range []struct {
		name          string
		stored, patch [][2]string // url, credential
		want          []string
	}{
		{
			name:   "identity merge ignores an added or removed trailing slash",
			stored: [][2]string{{"https://a.example.com/v1/", "key-a"}, {"https://b.example.com/v1", "key-b"}},
			patch:  [][2]string{{"https://a.example.com/v1", ""}, {"https://b.example.com/v1/", ""}},
			want:   []string{"key-a", "key-b"},
		},
		{
			name:   "identity merge pairs exact URLs before trailing-slash variants",
			stored: [][2]string{{"https://a.example.com/v1", "plain"}, {"https://a.example.com/v1/", "slash"}},
			patch:  [][2]string{{"https://a.example.com/v1//", ""}, {"https://a.example.com/v1", ""}},
			want:   []string{"slash", "plain"},
		},
		{
			name:   "identity merge does not carry a credential to a different URL",
			stored: [][2]string{{"https://a.example.com/v1", "key-a"}},
			patch:  [][2]string{{"https://a.example.com/v2", ""}},
			want:   []string{""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource := func(entries [][2]string) map[string]interface{} {
				upstreams := make([]interface{}, 0, len(entries))
				for _, entry := range entries {
					upstreams = append(upstreams, externalUpstream(entry[0], entry[1]))
				}

				return map[string]interface{}{"spec": map[string]interface{}{"upstreams": upstreams}}
			}

			target := resource(tc.patch)
			mergeExcludedFields(target, resource(tc.stored), upstreamExcludeFields, upstreamMergeKeys)

			for i, want := range tc.want {
				assert.Equal(t, want, upstreamCredential(t, target, i))
			}
		})
	}

	t.Run("do not merge non-excluded fields", func(t *testing.T) {
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"type": "new-type",
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"type":        "old-type",
				"credentials": "token",
			},
		}
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		// type should not be overridden
		assert.Equal(t, "new-type", target["spec"].(map[string]interface{})["type"])
		// credentials should be merged
		assert.Equal(t, "token", target["spec"].(map[string]interface{})["credentials"])
	})

	t.Run("do not backfill non-excluded nested empty map", func(t *testing.T) {
		// The stored resource carries spec.config.metrics: {}; a PATCH omitting
		// metrics must not resurrect it as an empty map.
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"type": "new-type",
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"type": "old-type",
				"config": map[string]interface{}{
					"metrics": map[string]interface{}{},
				},
			},
		}
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		spec := target["spec"].(map[string]interface{})
		assert.NotContains(t, spec, "config")
	})

	t.Run("do not backfill non-excluded non-empty config subtree", func(t *testing.T) {
		// Even a non-empty config subtree with no excluded fields must not be
		// re-created when the PATCH omits it.
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"type": "new-type",
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"type": "old-type",
				"config": map[string]interface{}{
					"metrics": map[string]interface{}{
						"enabled": true,
					},
				},
			},
		}
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		spec := target["spec"].(map[string]interface{})
		assert.NotContains(t, spec, "config")
	})

	t.Run("backfill excluded field through omitted intermediate maps", func(t *testing.T) {
		// The PATCH replaces spec wholesale; spec.credentials.kubeconfig is
		// excluded, so the intermediate maps must be created to reach it,
		// while the non-excluded spec.config sibling stays absent.
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"type": "new-type",
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"type": "old-type",
				"config": map[string]interface{}{
					"metrics": map[string]interface{}{},
				},
				"credentials": map[string]interface{}{
					"kubeconfig": "kubeconfig-content",
				},
			},
		}
		excludeFields := map[string]struct{}{
			"spec.credentials.kubeconfig": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		assert.Equal(t, map[string]interface{}{
			"spec": map[string]interface{}{
				"type": "new-type",
				"credentials": map[string]interface{}{
					"kubeconfig": "kubeconfig-content",
				},
			},
		}, target)
	})

	t.Run("do not fabricate top-level subtree the PATCH omits", func(t *testing.T) {
		// A PATCH that never mentions spec must not gain a fabricated spec:
		// the storage layer only updates columns the PATCH provides, so the
		// stored excluded fields survive on their own.
		target := map[string]interface{}{
			"metadata": map[string]interface{}{"name": "c1"},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"credentials": "hf_secret_token",
			},
		}
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		assert.Equal(t, map[string]interface{}{
			"metadata": map[string]interface{}{"name": "c1"},
		}, target)
	})

	t.Run("do not replace explicit null subtree without excluded fields", func(t *testing.T) {
		target := map[string]interface{}{
			"spec": map[string]interface{}{
				"config": nil,
			},
		}
		source := map[string]interface{}{
			"spec": map[string]interface{}{
				"config": map[string]interface{}{
					"metrics": map[string]interface{}{},
				},
			},
		}
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
		}

		mergeExcludedFields(target, source, excludeFields, nil)

		// config stays null; the non-excluded empty metrics map is not
		// resurrected inside it.
		assert.Nil(t, target["spec"].(map[string]interface{})["config"])
	})
}

func Test_extractStructTagConfig_arrayMergeKeys(t *testing.T) {
	t.Run("external endpoint upstreams declare identity keys", func(t *testing.T) {
		mergeKeys := extractStructTagConfig(reflect.TypeOf(v1.ExternalEndpoint{})).arrayMergeKeys

		assert.Equal(t, []string{"upstream.url", "endpoint_ref"}, mergeKeys["spec.upstreams"])
	})

	t.Run("static node cluster nodes declare identity keys", func(t *testing.T) {
		mergeKeys := extractStructTagConfig(reflect.TypeOf(v1.StaticNodeCluster{})).arrayMergeKeys

		assert.Equal(t, []string{"ip"}, mergeKeys["spec.nodes"])
	})

	t.Run("struct without mergekey tags yields no entries", func(t *testing.T) {
		mergeKeys := extractStructTagConfig(reflect.TypeOf(v1.ApiKey{})).arrayMergeKeys

		assert.Empty(t, mergeKeys)
	})

	t.Run("panics when an array holds a masked field without a mergekey tag", func(t *testing.T) {
		type entry struct {
			Name   string `json:"name"`
			Secret string `json:"secret" api:"-"`
		}

		type spec struct {
			Entries []entry `json:"entries"`
		}

		type object struct {
			Spec spec `json:"spec"`
		}

		assert.Panics(t, func() {
			extractStructTagConfig(reflect.TypeOf(object{}))
		})
	})

	t.Run("does not panic when the whole array is masked", func(t *testing.T) {
		type entry struct {
			Name   string `json:"name"`
			Secret string `json:"secret" api:"-"`
		}

		type spec struct {
			Entries []entry `json:"entries" api:"-"`
		}

		type object struct {
			Spec spec `json:"spec"`
		}

		assert.NotPanics(t, func() {
			extractStructTagConfig(reflect.TypeOf(object{}))
		})
	})
}

func Test_buildSelectParam(t *testing.T) {
	t.Run("build select param from excluded fields", func(t *testing.T) {
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
			"status.sk_value":  {},
		}

		result := buildSelectParam(excludeFields)

		// Should contain both spec and status (order may vary)
		assert.Contains(t, result, "spec")
		assert.Contains(t, result, "status")
	})

	t.Run("return empty for no excluded fields", func(t *testing.T) {
		excludeFields := map[string]struct{}{}

		result := buildSelectParam(excludeFields)

		assert.Equal(t, "", result)
	})

	t.Run("handle single excluded field", func(t *testing.T) {
		excludeFields := map[string]struct{}{
			"spec.credentials": {},
		}

		result := buildSelectParam(excludeFields)

		assert.Equal(t, "spec", result)
	})
}

func Test_isEmptyValue(t *testing.T) {
	t.Run("nil is empty", func(t *testing.T) {
		assert.True(t, isEmptyValue(nil))
	})

	t.Run("empty string is empty", func(t *testing.T) {
		assert.True(t, isEmptyValue(""))
	})

	t.Run("non-empty string is not empty", func(t *testing.T) {
		assert.False(t, isEmptyValue("hello"))
	})

	t.Run("empty map is empty", func(t *testing.T) {
		assert.True(t, isEmptyValue(map[string]interface{}{}))
	})

	t.Run("non-empty map is not empty", func(t *testing.T) {
		assert.False(t, isEmptyValue(map[string]interface{}{"key": "value"}))
	})

	t.Run("empty array is empty", func(t *testing.T) {
		assert.True(t, isEmptyValue([]interface{}{}))
	})

	t.Run("non-empty array is not empty", func(t *testing.T) {
		assert.False(t, isEmptyValue([]interface{}{1, 2, 3}))
	})

	t.Run("number is not empty", func(t *testing.T) {
		assert.False(t, isEmptyValue(0))
		assert.False(t, isEmptyValue(42))
	})
}

func TestIsSoftDeleteRequest(t *testing.T) {
	tests := []struct {
		name        string
		requestBody map[string]interface{}
		expected    bool
	}{
		{
			name: "soft delete with metadata.deletion_timestamp set to timestamp string",
			requestBody: map[string]interface{}{
				"metadata": map[string]interface{}{
					"name":               "test-resource",
					"deletion_timestamp": "2025-12-29T06:09:38.917Z",
				},
			},
			expected: true,
		},
		{
			name: "soft delete with metadata.deletion_timestamp set to non-empty value",
			requestBody: map[string]interface{}{
				"metadata": map[string]interface{}{
					"deletion_timestamp": "some-value",
				},
			},
			expected: true,
		},
		{
			name: "not a soft delete - no deletion_timestamp field",
			requestBody: map[string]interface{}{
				"metadata": map[string]interface{}{
					"name": "test-resource",
				},
				"spec": map[string]interface{}{
					"field": "value",
				},
			},
			expected: false,
		},
		{
			name: "not a soft delete - metadata.deletion_timestamp is nil",
			requestBody: map[string]interface{}{
				"metadata": map[string]interface{}{
					"name":               "test-resource",
					"deletion_timestamp": nil,
				},
			},
			expected: false,
		},
		{
			name: "not a soft delete - metadata.deletion_timestamp is empty string",
			requestBody: map[string]interface{}{
				"metadata": map[string]interface{}{
					"name":               "test-resource",
					"deletion_timestamp": "",
				},
			},
			expected: false,
		},
		{
			name:        "empty request body",
			requestBody: map[string]interface{}{},
			expected:    false,
		},
		{
			name: "metadata is not a map",
			requestBody: map[string]interface{}{
				"metadata": "invalid-type",
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := request.IsSoftDeleteRequest(tt.requestBody)
			assert.Equal(t, tt.expected, result, "IsSoftDeleteRequest() should return %v for %s", tt.expected, tt.name)
		})
	}
}
