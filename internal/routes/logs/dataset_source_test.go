package logs

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/storage"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

const (
	sourceSecret = "test-jwt-secret"
	sourceJobID  = 42
)

func buildingDataset() v1.Dataset {
	return v1.Dataset{
		ID:       5,
		Metadata: &v1.Metadata{Name: "peak", Workspace: "ws1"},
		Spec: &v1.DatasetSpec{SourceType: v1.DatasetSourceAccessLog, AccessLog: &v1.DatasetAccessLog{
			EndpointType: v1.DatasetEndpointTypeEndpoint, Endpoint: "qwen",
			StartTime: "2026-12-20T01:00:00+00:00", EndTime: "2026-12-20T10:00:00+08:00",
		}},
		Status: &v1.DatasetStatus{Phase: v1.DatasetPhaseBUILDING, JobID: sourceJobID},
	}
}

func jobToken(t *testing.T, jobID int, workspace string, expiry time.Duration) string {
	t.Helper()

	token, err := auth.SignJobArtifactToken(sourceSecret, jobID, workspace, time.Now().Add(expiry))
	require.NoError(t, err)

	return token
}

func getSource(t *testing.T, storeURL string, datasets []v1.Dataset, token, query string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)

	store := storagemocks.NewMockStorage(t)
	store.On("ListDataset", storage.ListOption{Filters: []storage.Filter{
		{Column: "metadata->name", Operator: "eq", Value: `"peak"`},
		{Column: "metadata->workspace", Operator: "eq", Value: `"ws1"`},
	}}).Return(datasets, nil).Maybe()

	router := gin.New()
	// A middleware that refuses everybody shows that user auth is not involved.
	refuse := func(c *gin.Context) { c.AbortWithStatus(http.StatusTeapot) }
	RegisterDatasetSourceRoutes(router.Group("/api/v1"), []gin.HandlerFunc{refuse},
		&Dependencies{Storage: store, HTTPClient: &util.DefaultHTTPClient{}, AITraceStoreURL: storeURL, JwtSecret: sourceSecret})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/datasets/ws1/peak/source"+query, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	return w
}

func TestDatasetSourceAuthorization(t *testing.T) {
	userJWT, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "user-1", "role": "service_role", "typ": "job-artifact", "job_id": sourceJobID, "workspace": "ws1",
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(sourceSecret))
	require.NoError(t, err)

	valid := jobToken(t, sourceJobID, "ws1", time.Hour)

	tests := []struct {
		name   string
		token  string
		change func(ds *v1.Dataset)
		want   int
	}{
		{name: "the build job", token: valid, want: http.StatusOK},
		{name: "no token", want: http.StatusUnauthorized},
		{name: "user session token", token: userJWT, want: http.StatusUnauthorized},
		{name: "API key", token: "sk_abc", want: http.StatusUnauthorized},
		{name: "expired token", token: jobToken(t, sourceJobID, "ws1", -time.Hour), want: http.StatusUnauthorized},
		{name: "another job", token: jobToken(t, 43, "ws1", time.Hour), want: http.StatusForbidden},
		{name: "same id in another workspace", token: jobToken(t, sourceJobID, "ws2", time.Hour), want: http.StatusForbidden},
		{name: "job_id not written yet", token: valid, change: func(ds *v1.Dataset) {
			ds.Status = &v1.DatasetStatus{Phase: v1.DatasetPhasePENDING}
		}, want: http.StatusConflict},
		{name: "no status yet", token: valid, change: func(ds *v1.Dataset) { ds.Status = nil }, want: http.StatusConflict},
		{name: "ready", token: valid, change: func(ds *v1.Dataset) { ds.Status.Phase = v1.DatasetPhaseREADY }, want: http.StatusForbidden},
		{name: "failed", token: valid, change: func(ds *v1.Dataset) { ds.Status.Phase = v1.DatasetPhaseFAILED }, want: http.StatusForbidden},
		{name: "cancelled", token: valid, change: func(ds *v1.Dataset) {
			ds.Status = &v1.DatasetStatus{Phase: v1.DatasetPhaseCANCELLED}
		}, want: http.StatusForbidden},
		{name: "deleted", token: valid, change: func(ds *v1.Dataset) {
			ds.Status = &v1.DatasetStatus{Phase: v1.DatasetPhaseDELETED}
		}, want: http.StatusForbidden},
		{name: "cancel requested", token: valid, change: func(ds *v1.Dataset) { ds.Spec.Cancel = true }, want: http.StatusForbidden},
		{name: "being deleted", token: valid, change: func(ds *v1.Dataset) {
			ds.Metadata.DeletionTimestamp = "2026-12-21T00:00:00Z"
		}, want: http.StatusForbidden},
		{name: "built-in", token: valid, change: func(ds *v1.Dataset) {
			ds.Spec = &v1.DatasetSpec{SourceType: v1.DatasetSourceBuiltin}
		}, want: http.StatusForbidden},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeVL{responses: []string{`{"request_id":"r1","_time":"2026-12-20T01:30:00Z","request_body":"SECRET"}` + "\n"}}
			server := fake.server(t)

			defer server.Close()

			ds := buildingDataset()
			if tt.change != nil {
				tt.change(&ds)
			}

			w := getSource(t, server.URL, []v1.Dataset{ds}, tt.token, "")
			assert.Equal(t, tt.want, w.Code, w.Body.String())

			if tt.want != http.StatusOK {
				assert.Empty(t, fake.queries, "the trace store must not be queried")
				assert.NotContains(t, w.Body.String(), "SECRET")
			}
		})
	}

	t.Run("missing dataset", func(t *testing.T) {
		assert.Equal(t, http.StatusForbidden, getSource(t, "http://unused", nil, valid, "").Code)
	})

	t.Run("no trace store", func(t *testing.T) {
		assert.Equal(t, http.StatusNotImplemented, getSource(t, "", []v1.Dataset{buildingDataset()}, valid, "").Code)
	})
}

func TestDatasetSourceScopeComesFromSpec(t *testing.T) {
	record := `{"request_id":"r1","_time":"2026-12-20T01:30:00Z","prompt_tokens":"7","completion_tokens":"3","user_agent":"curl",` +
		`"body_chunked":"true","request_chunks":"1","api_key_id":"key-1","response_body":"RESPONSE"}` + "\n"
	fake := &fakeVL{responses: []string{record, chunkLine("r1", "request", 0, `{"messages":[]}`)}}
	params := []url.Values{}
	inner := fake.server(t)

	defer inner.Close()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		params = append(params, r.URL.Query())
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	w := getSource(t, server.URL, []v1.Dataset{buildingDataset()}, jobToken(t, sourceJobID, "ws1", time.Hour),
		"?workspace=other&endpoint_name=other&endpoint=other&start=2000-01-01T00:00:00Z&end=2030-01-01T00:00:00Z&limit=500&status=500")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	require.Len(t, fake.queries, 2)
	assert.Equal(t, `(workspace:="ws1") NOT record_type:* endpoint_name:="qwen" endpoint_type:="endpoint" response_status:="200" `+
		generationClause+` | sort by (_time, request_id) desc offset 0 limit 50 | fields `+requestProjection, fake.queries[0])
	assert.Equal(t, "2026-12-20T01:00:00Z", params[0].Get("start"))
	assert.Equal(t, "2026-12-20T02:00:00Z", params[0].Get("end"))
	assert.Contains(t, fake.queries[1], `(workspace:="ws1") record_type:="chunk" chunk_kind:="request"`)
	assert.NotContains(t, requestProjection, "response")

	assert.JSONEq(t, `{"items":[{"request_id":"r1","time":"2026-12-20T01:30:00Z","prompt_tokens":7,"completion_tokens":3,
		"user_agent":"curl","request_body":"{\"messages\":[]}","body_truncated":false,"body_incomplete":false}]}`, w.Body.String())
}

const generationClause = `request_uri:~"/(completions|messages|responses)/?([?]|$)" (stream_state:="completed" OR stream_state:="" OR NOT stream_state:*)`

func TestDatasetSourceFilters(t *testing.T) {
	const key = "6f1c2d3e-0000-4000-8000-000000000001"

	tests := []struct {
		name   string
		source v1.DatasetAccessLog
		want   string
	}{
		{"none", v1.DatasetAccessLog{}, `response_status:="200" `},
		{"own endpoints", v1.DatasetAccessLog{EndpointType: "endpoint"}, `endpoint_type:="endpoint" response_status:="200" `},
		{"external endpoint", v1.DatasetAccessLog{EndpointType: "external-endpoint", Endpoint: "gpt"},
			`endpoint_name:="gpt" endpoint_type:="external-endpoint" response_status:="200" `},
		{"API key", v1.DatasetAccessLog{APIKeyID: key}, `response_status:="200" api_key_id:="` + key + `" `},
		{"model", v1.DatasetAccessLog{Model: "qwen3"}, `response_status:="200" (request_model:="qwen3" OR response_model:="qwen3") `},
		{"all", v1.DatasetAccessLog{EndpointType: "endpoint", Endpoint: "qwen", APIKeyID: key, Model: "qwen3"},
			`endpoint_name:="qwen" endpoint_type:="endpoint" response_status:="200" api_key_id:="` + key +
				`" (request_model:="qwen3" OR response_model:="qwen3") `},
		{"escaped", v1.DatasetAccessLog{Endpoint: `a" OR workspace:*`, Model: `m\" | fields *`},
			`endpoint_name:="a\" OR workspace:*" response_status:="200" ` +
				`(request_model:="m\\\" | fields *" OR response_model:="m\\\" | fields *") `},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeVL{}
			server := fake.server(t)

			defer server.Close()

			ds := buildingDataset()
			tt.source.StartTime, tt.source.EndTime = ds.Spec.AccessLog.StartTime, ds.Spec.AccessLog.EndTime
			ds.Spec.AccessLog = &tt.source

			w := getSource(t, server.URL, []v1.Dataset{ds}, jobToken(t, sourceJobID, "ws1", time.Hour), "?api_key_id=x&model=y")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			require.Len(t, fake.queries, 1)
			assert.Equal(t, `(workspace:="ws1") NOT record_type:* `+tt.want+generationClause+
				` | sort by (_time, request_id) desc offset 0 limit 50 | fields `+requestProjection, fake.queries[0])
		})
	}
}

func TestDatasetSourceCursor(t *testing.T) {
	page := func(times ...string) string {
		var b strings.Builder
		for i := range datasetSourcePageSize {
			fmt.Fprintf(&b, `{"request_id":"r%d","_time":%q}`+"\n", i, times[min(i, len(times)-1)])
		}

		return b.String()
	}

	const (
		early = "2026-12-20T01:10:00.5Z"
		late  = "2026-12-20T01:20:00Z"
	)

	tests := []struct {
		name, before, response string
		wantEnd, wantOffset    string
		wantNext               string
	}{
		{"first page", "", page(late, early), "2026-12-20T02:00:00Z", "offset 0", early + ",49"},
		{"next page", late + ",3", page(early), "2026-12-20T01:20:00.000000001Z", "offset 3", early + ",50"},
		{"a page with one time", early + ",50", page(early), "2026-12-20T01:10:00.500000001Z", "offset 50", early + ",100"},
		{"last page", early + ",100", `{"request_id":"r","_time":"` + early + `"}` + "\n", "2026-12-20T01:10:00.500000001Z", "offset 100", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got url.Values

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.URL.Query()
				_, _ = w.Write([]byte(tt.response))
			}))
			defer server.Close()

			w := getSource(t, server.URL, []v1.Dataset{buildingDataset()}, jobToken(t, sourceJobID, "ws1", time.Hour), "?before="+url.QueryEscape(tt.before))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var resp DatasetSourceResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tt.wantNext, resp.NextBefore)
			assert.Equal(t, "2026-12-20T01:00:00Z", got.Get("start"))
			assert.Equal(t, tt.wantEnd, got.Get("end"))
			assert.Contains(t, got.Get("query"), tt.wantOffset+" limit 50")
		})
	}

	for name, before := range map[string]string{
		"after the range":  "2026-12-20T03:00:00Z,0",
		"at the end":       "2026-12-20T02:00:00Z,0",
		"before the range": "2026-12-20T00:59:59Z,0",
		"no count":         late,
		"negative count":   late + ",-1",
		"not a time":       "x,1",
		"injection":        `2026-12-20T01:20:00Z,0 | fields *`,
	} {
		t.Run(name, func(t *testing.T) {
			w := getSource(t, "http://unused", []v1.Dataset{buildingDataset()}, jobToken(t, sourceJobID, "ws1", time.Hour), "?before="+url.QueryEscape(before))
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

// A page ends early when the bodies are large, and still returns one record that
// is larger than the bound.
func TestDatasetSourceEndsAPageWithLargeBodies(t *testing.T) {
	record := func(id, at string, chunks int) string {
		return fmt.Sprintf(`{"request_id":%q,"_time":%q,"body_chunked":"true","request_chunks":"%d"}`+"\n", id, at, chunks)
	}

	const (
		first  = "2026-12-20T01:30:00Z"
		second = "2026-12-20T01:20:00Z"
	)

	tests := []struct {
		name, response, wantNext string
		wantIDs                  []string
	}{
		{"within the bound", record("a", first, 16) + record("b", second, 16), "", []string{"a", "b"}},
		{"over the bound", record("a", first, 16) + record("b", second, 16) + record("c", second, 1), second + ",1", []string{"a", "b"}},
		{"one record over the bound", record("a", first, 100) + record("b", second, 1), first + ",1", []string{"a"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var chunkQuery string

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if q := r.URL.Query().Get("query"); strings.Contains(q, "chunk_data") {
					chunkQuery = q
					return
				}

				_, _ = w.Write([]byte(tt.response))
			}))
			defer server.Close()

			w := getSource(t, server.URL, []v1.Dataset{buildingDataset()}, jobToken(t, sourceJobID, "ws1", time.Hour), "")
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var resp DatasetSourceResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

			ids := make([]string, 0, len(resp.Items))
			for _, item := range resp.Items {
				ids = append(ids, item.RequestID)
			}

			assert.Equal(t, tt.wantIDs, ids)
			assert.Equal(t, tt.wantNext, resp.NextBefore)
			assert.Contains(t, chunkQuery, `request_id:in("`+strings.Join(tt.wantIDs, `","`)+`")`)
		})
	}
}

func TestDatasetSourceStoreError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer server.Close()

	w := getSource(t, server.URL, []v1.Dataset{buildingDataset()}, jobToken(t, sourceJobID, "ws1", time.Hour), "")
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.JSONEq(t, `{"error":"failed to query trace store"}`, w.Body.String())

}
