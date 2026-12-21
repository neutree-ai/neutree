package benchmarks

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/internal/dataset/builtin"
	"github.com/neutree-ai/neutree/pkg/storage"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

const (
	testSecret = "test-jwt-secret"
	testJobID  = 42
)

var testContent = []byte("compressed content")

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func runningBenchmark() *v1.Benchmark {
	requests, seconds := 20, 1800

	return &v1.Benchmark{
		ID:       5,
		Metadata: &v1.Metadata{Name: "bm", Workspace: "ws1"},
		Spec: &v1.BenchmarkSpec{
			Endpoint: "qwen", Dataset: "peak", LevelTimeoutSeconds: &seconds,
			Levels: []v1.BenchmarkLevel{{Concurrency: 1, Requests: &requests}},
		},
		Status: &v1.BenchmarkStatus{
			Phase: v1.BenchmarkPhaseRUNNING, JobID: testJobID,
			Target:  &v1.BenchmarkTarget{ServedModel: "qwen-served"},
			Dataset: &v1.BenchmarkDataset{ID: 7, Name: "peak", ContentSHA256: digest(testContent)},
		},
	}
}

func jobToken(t *testing.T, secret string, jobID int, workspace string, expiry time.Duration) string {
	t.Helper()

	token, err := auth.SignJobArtifactToken(secret, jobID, workspace, time.Now().Add(expiry))
	require.NoError(t, err)

	return token
}

func get(t *testing.T, store *storagemocks.MockStorage, benchmark *v1.Benchmark, path, token string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)

	rows := []v1.Benchmark{}
	if benchmark != nil {
		rows = append(rows, *benchmark)
	}

	store.On("ListBenchmark", storage.ListOption{Filters: []storage.Filter{
		{Column: "metadata->name", Operator: "eq", Value: `"bm"`},
		{Column: "metadata->workspace", Operator: "eq", Value: `"ws1"`},
	}}).Return(rows, nil).Maybe()

	router := gin.New()
	// A middleware that refuses everybody shows that user auth is not involved.
	refuse := func(c *gin.Context) { c.AbortWithStatus(http.StatusTeapot) }
	RegisterBenchmarkJobRoutes(router.Group("/api/v1"), []gin.HandlerFunc{refuse}, &Dependencies{Storage: store, JwtSecret: testSecret})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/benchmarks/ws1/bm/"+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	return w
}

func withEndpoint(store *storagemocks.MockStorage, serviceURL string) {
	store.On("ListEndpoint", mock.Anything).Return([]v1.Endpoint{{Status: &v1.EndpointStatus{ServiceURL: serviceURL}}}, nil).Maybe()
}

func TestRun(t *testing.T) {
	store := storagemocks.NewMockStorage(t)
	withEndpoint(store, "http://gateway/workspace/ws1/endpoint/qwen")

	w := get(t, store, runningBenchmark(), "run", jobToken(t, testSecret, testJobID, "ws1", time.Hour))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))

	key, err := auth.BenchmarkGatewayKey(testSecret, 5, testJobID)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"base_url": "http://gateway/workspace/ws1/endpoint/qwen", "api_key": "`+key+`", "model": "qwen-served",
		"levels": [{"concurrency": 1, "requests": 20}], "level_timeout_seconds": 1800, "content_sha256": "`+digest(testContent)+`"
	}`, w.Body.String())

	store = storagemocks.NewMockStorage(t)
	withEndpoint(store, "")
	assert.Equal(t, http.StatusConflict, get(t, store, runningBenchmark(), "run", jobToken(t, testSecret, testJobID, "ws1", time.Hour)).Code)
}

func TestRunMaxModelLen(t *testing.T) {
	for args, want := range map[string]any{
		`{"max_model_len":8192}`:   8192.0,
		`{"max_model_len":0}`:      nil,
		`{"max_model_len":1.5}`:    nil,
		`{"max_model_len":"8192"}`: nil,
		`{"max-model-len":8192}`:   nil,
		`{"dtype":"auto"}`:         nil,
		`null`:                     nil,
	} {
		t.Run(args, func(t *testing.T) {
			store := storagemocks.NewMockStorage(t)
			withEndpoint(store, "http://gateway/workspace/ws1/endpoint/qwen")

			benchmark := runningBenchmark()
			require.NoError(t, json.Unmarshal([]byte(args), &benchmark.Status.Target.EngineArgs))

			w := get(t, store, benchmark, "run", jobToken(t, testSecret, testJobID, "ws1", time.Hour))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var body map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, want, body["max_model_len"])
		})
	}
}

func TestJobAuthorization(t *testing.T) {
	userJWT, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "user-1", "role": "service_role", "typ": "job-artifact", "job_id": testJobID, "workspace": "ws1",
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(testSecret))
	require.NoError(t, err)

	key, err := auth.BenchmarkGatewayKey(testSecret, 5, testJobID)
	require.NoError(t, err)

	valid := jobToken(t, testSecret, testJobID, "ws1", time.Hour)

	tests := []struct {
		name   string
		token  string
		change func(b *v1.Benchmark)
		want   int
	}{
		{name: "no token", want: http.StatusUnauthorized},
		{name: "user session token", token: userJWT, want: http.StatusUnauthorized},
		{name: "API key", token: "sk_abc", want: http.StatusUnauthorized},
		{name: "the gateway key itself", token: key, want: http.StatusUnauthorized},
		{name: "expired token", token: jobToken(t, testSecret, testJobID, "ws1", -time.Hour), want: http.StatusUnauthorized},
		{name: "token of another installation", token: jobToken(t, "other", testJobID, "ws1", time.Hour), want: http.StatusUnauthorized},
		{name: "another job", token: jobToken(t, testSecret, 43, "ws1", time.Hour), want: http.StatusForbidden},
		{name: "another workspace", token: jobToken(t, testSecret, testJobID, "ws2", time.Hour), want: http.StatusForbidden},
		{name: "no status yet", token: valid, change: func(b *v1.Benchmark) { b.Status = nil }, want: http.StatusConflict},
		{name: "no job yet", token: valid, change: func(b *v1.Benchmark) {
			b.Status = &v1.BenchmarkStatus{Phase: v1.BenchmarkPhasePENDING}
		}, want: http.StatusConflict},
		{name: "cancelled", token: valid, change: func(b *v1.Benchmark) { b.Spec.Cancel = true }, want: http.StatusForbidden},
		{name: "being deleted", token: valid, change: func(b *v1.Benchmark) {
			b.Metadata.DeletionTimestamp = "2026-12-22T00:00:00Z"
		}, want: http.StatusForbidden},
		{name: "succeeded", token: valid, change: func(b *v1.Benchmark) { b.Status.Phase = v1.BenchmarkPhaseSUCCEEDED }, want: http.StatusForbidden},
		{name: "failed", token: valid, change: func(b *v1.Benchmark) { b.Status.Phase = v1.BenchmarkPhaseFAILED }, want: http.StatusForbidden},
		{name: "succeeded and cleaned up", token: valid, change: func(b *v1.Benchmark) {
			b.Status.Phase, b.Status.JobID = v1.BenchmarkPhaseSUCCEEDED, 0
		}, want: http.StatusForbidden},
	}

	for _, path := range []string{"run", "content"} {
		for _, tt := range tests {
			t.Run(path+"/"+tt.name, func(t *testing.T) {
				benchmark := runningBenchmark()
				if tt.change != nil {
					tt.change(benchmark)
				}

				w := get(t, storagemocks.NewMockStorage(t), benchmark, path, tt.token)
				assert.Equal(t, tt.want, w.Code, w.Body.String())
				assert.NotContains(t, w.Body.String(), "bench_")
			})
		}

		t.Run(path+"/unknown benchmark", func(t *testing.T) {
			assert.Equal(t, http.StatusForbidden, get(t, storagemocks.NewMockStorage(t), nil, path, valid).Code)
		})
	}
}

func TestContent(t *testing.T) {
	stored := func(content []byte) func(*storagemocks.MockStorage) {
		return func(store *storagemocks.MockStorage) {
			store.On("CallDatabaseFunction", "read_dataset_content", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
				encoded := base64.StdEncoding.EncodeToString(content)
				*args.Get(2).(**string) = &encoded //nolint:errcheck
			}).Return(nil)
		}
	}
	extracted := &v1.Dataset{ID: 7, Metadata: &v1.Metadata{Name: "peak"}, Spec: &v1.DatasetSpec{SourceType: v1.DatasetSourceAccessLog}}
	deleted := &v1.Dataset{ID: 7, Metadata: &v1.Metadata{Name: "peak", DeletionTimestamp: "2026-12-22T00:00:00Z"}, Spec: extracted.Spec}

	for name, tt := range map[string]struct {
		dataset *v1.Dataset
		err     error
		content func(*storagemocks.MockStorage)
		want    int
	}{
		"unchanged":                     {extracted, nil, stored(testContent), http.StatusOK},
		"changed":                       {extracted, nil, stored([]byte("other")), http.StatusGone},
		"being deleted":                 {deleted, nil, nil, http.StatusGone},
		"deleted, or recreated by name": {nil, storage.ErrResourceNotFound, nil, http.StatusGone},
		"the database does not answer":  {nil, errors.New("boom"), nil, http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			store := storagemocks.NewMockStorage(t)
			store.On("GetDataset", "7").Return(tt.dataset, tt.err)

			if tt.content != nil {
				tt.content(store)
			}

			w := get(t, store, runningBenchmark(), "content", jobToken(t, testSecret, testJobID, "ws1", time.Hour))
			require.Equal(t, tt.want, w.Code, w.Body.String())

			if tt.want == http.StatusOK {
				assert.Equal(t, testContent, w.Body.Bytes())
				assert.Equal(t, "application/zstd", w.Header().Get("Content-Type"))
			}
		})
	}

	t.Run("built-in", func(t *testing.T) {
		entries, err := builtin.List()
		require.NoError(t, err)

		store := storagemocks.NewMockStorage(t)
		store.On("GetDataset", "7").Return(&v1.Dataset{
			ID: 7, Metadata: &v1.Metadata{Name: entries[0].Name}, Spec: &v1.DatasetSpec{SourceType: v1.DatasetSourceBuiltin},
		}, nil)

		benchmark := runningBenchmark()
		benchmark.Status.Dataset.ContentSHA256 = entries[0].ContentSHA256

		w := get(t, store, benchmark, "content", jobToken(t, testSecret, testJobID, "ws1", time.Hour))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, entries[0].ContentSHA256, digest(w.Body.Bytes()))
	})
}
