package jobs

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/pkg/storage"
	"github.com/neutree-ai/neutree/pkg/storage/mocks"
)

const testSecret = "test-jwt-secret"

func runningJob() v1.Job {
	return v1.Job{
		ID:       42,
		Metadata: &v1.Metadata{Name: "hello", Workspace: "default"},
		Spec:     &v1.JobSpec{Cluster: "k8s"},
		Status:   &v1.JobStatus{Phase: v1.JobPhaseRUNNING, RuntimeRef: "job-42"},
	}
}

func uploadToken(t *testing.T, jobID int, workspace string) string {
	t.Helper()

	token, err := auth.SignJobArtifactToken(testSecret, jobID, workspace, time.Now().Add(time.Hour))
	require.NoError(t, err)

	return token
}

// newRouter registers the routes with an identity middleware that lets every
// user through as user-123, the way the auth middleware would.
func newRouter(store *mocks.MockStorage) *gin.Engine {
	gin.SetMode(gin.TestMode)

	identity := func(c *gin.Context) { c.Set("user_id", "user-123") }
	router := gin.New()
	RegisterJobArtifactRoutes(router.Group("/api/v1"), []gin.HandlerFunc{identity}, &Dependencies{Storage: store, JwtSecret: testSecret})

	return router
}

func allowRead(store *mocks.MockStorage) {
	store.On("CallDatabaseFunction", "has_permission", map[string]interface{}{
		"user_uuid": "user-123", "required_permission": "job:read", "workspace": "default",
	}, mock.Anything).Run(func(args mock.Arguments) {
		*args.Get(2).(*bool) = true
	}).Return(nil)
}

func expectJob(store *mocks.MockStorage, job v1.Job) {
	store.On("ListJob", mock.Anything).Return([]v1.Job{job}, nil)
}

func expectPut(store *mocks.MockStorage, result string) *mock.Call {
	return store.On("CallDatabaseFunction", "put_job_artifact", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		*args.Get(2).(*string) = result
	}).Return(nil)
}

func put(t *testing.T, router *gin.Engine, path, token string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodPut, path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	return w
}

func errorOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()

	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))

	return body["error"]
}

func sha(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

func TestPutJobArtifact_StoresJSON(t *testing.T) {
	store := mocks.NewMockStorage(t)
	expectJob(store, runningJob())

	var params map[string]interface{}

	expectPut(store, "ok").Run(func(args mock.Arguments) {
		params = args.Get(1).(map[string]interface{})
		*args.Get(2).(*string) = "ok"
	})

	body := []byte(`{"count": 123}`)
	w := put(t, newRouter(store), "/api/v1/jobs/default/hello/artifacts/result.json", uploadToken(t, 42, "default"), body,
		map[string]string{"Content-Type": "application/json; charset=utf-8", "Content-SHA256": strings.ToUpper(sha(body))})

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var got v1.JobArtifact
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, v1.JobArtifact{Name: "result.json", ContentType: "application/json; charset=utf-8", Size: int64(len(body)), SHA256: sha(body)}, got)

	assert.Equal(t, 42, params["p_job_id"])
	assert.Equal(t, "result.json", params["p_name"])
	assert.Equal(t, base64.StdEncoding.EncodeToString(body), params["p_data"])
	assert.Equal(t, sha(body), params["p_sha256"])
	assert.Equal(t, true, params["p_parse_json"])
	assert.Equal(t, maxJobArtifacts, params["p_max_files"])
	assert.Equal(t, maxJobArtifactBytes, params["p_max_total_bytes"])
}

func TestPutJobArtifact_DefaultContentTypeAndOverwrite(t *testing.T) {
	store := mocks.NewMockStorage(t)
	expectJob(store, runningJob())

	var params []map[string]interface{}

	expectPut(store, "ok").Run(func(args mock.Arguments) {
		params = append(params, args.Get(1).(map[string]interface{}))
		*args.Get(2).(*string) = "ok"
	})

	router := newRouter(store)
	token := uploadToken(t, 42, "default")

	// A retry of the same upload must succeed again.
	for _, body := range [][]byte{[]byte("a,b\n1,2\n"), []byte("a,b\n3,4\n")} {
		w := put(t, router, "/api/v1/jobs/default/hello/artifacts/rows.csv", token, body, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}

	require.Len(t, params, 2)
	assert.Equal(t, defaultArtifactContentType, params[1]["p_content_type"])
	assert.Equal(t, false, params[1]["p_parse_json"])
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte("a,b\n3,4\n")), params[1]["p_data"])
}

func TestPutJobArtifact_Unauthorized(t *testing.T) {
	wrongKey, err := auth.SignJobArtifactToken("other-secret", 42, "default", time.Now().Add(time.Hour))
	require.NoError(t, err)

	for name, token := range map[string]string{"no token": "", "other key": wrongKey, "garbage": "abc"} {
		t.Run(name, func(t *testing.T) {
			w := put(t, newRouter(mocks.NewMockStorage(t)), "/api/v1/jobs/default/hello/artifacts/a.txt", token, []byte("x"), nil)
			assert.Equal(t, http.StatusUnauthorized, w.Code)
		})
	}
}

func TestPutJobArtifact_TokenForOtherJob(t *testing.T) {
	t.Run("other job id", func(t *testing.T) {
		store := mocks.NewMockStorage(t)
		expectJob(store, runningJob())

		w := put(t, newRouter(store), "/api/v1/jobs/default/hello/artifacts/a.txt", uploadToken(t, 43, "default"), []byte("x"), nil)
		assert.Equal(t, http.StatusForbidden, w.Code)
		store.AssertNotCalled(t, "CallDatabaseFunction", "put_job_artifact", mock.Anything, mock.Anything)
	})

	t.Run("other workspace", func(t *testing.T) {
		store := mocks.NewMockStorage(t)

		w := put(t, newRouter(store), "/api/v1/jobs/default/hello/artifacts/a.txt", uploadToken(t, 42, "team-a"), []byte("x"), nil)
		assert.Equal(t, http.StatusForbidden, w.Code)
		store.AssertNotCalled(t, "ListJob", mock.Anything)
	})
}

func TestPutJobArtifact_InvalidName(t *testing.T) {
	for _, name := range []string{"..", "a..b", ".", "a%20b", strings.Repeat("a", 129), "%C3%A9.txt"} {
		t.Run(name, func(t *testing.T) {
			w := put(t, newRouter(mocks.NewMockStorage(t)), "/api/v1/jobs/default/hello/artifacts/"+name,
				uploadToken(t, 42, "default"), []byte("x"), nil)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		})
	}
}

func TestPutJobArtifact_JobEnded(t *testing.T) {
	succeeded := runningJob()
	succeeded.Status.Phase = v1.JobPhaseSUCCEEDED

	deleting := runningJob()
	deleting.Metadata.DeletionTimestamp = "2026-11-29T10:00:00Z"

	for name, job := range map[string]v1.Job{"succeeded": succeeded, "deleting": deleting} {
		t.Run(name, func(t *testing.T) {
			store := mocks.NewMockStorage(t)
			expectJob(store, job)

			w := put(t, newRouter(store), "/api/v1/jobs/default/hello/artifacts/a.txt", uploadToken(t, 42, "default"), []byte("x"), nil)
			assert.Equal(t, http.StatusConflict, w.Code)
		})
	}
}

func TestPutJobArtifact_ShaMismatch(t *testing.T) {
	store := mocks.NewMockStorage(t)
	expectJob(store, runningJob())

	w := put(t, newRouter(store), "/api/v1/jobs/default/hello/artifacts/a.txt", uploadToken(t, 42, "default"), []byte("x"),
		map[string]string{"Content-SHA256": sha([]byte("y"))})

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, errorOf(t, w), "Content-SHA256 mismatch")
	store.AssertNotCalled(t, "CallDatabaseFunction", "put_job_artifact", mock.Anything, mock.Anything)
}

func TestPutJobArtifact_TooLarge(t *testing.T) {
	store := mocks.NewMockStorage(t)
	expectJob(store, runningJob())

	w := put(t, newRouter(store), "/api/v1/jobs/default/hello/artifacts/big.bin", uploadToken(t, 42, "default"),
		make([]byte, maxArtifactBytes+1), nil)

	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	assert.Contains(t, errorOf(t, w), "20 MiB")
}

func TestPutJobArtifact_DatabaseResults(t *testing.T) {
	tests := map[string]int{
		"too_many_files": http.StatusRequestEntityTooLarge,
		"quota_exceeded": http.StatusRequestEntityTooLarge,
		"conflict":       http.StatusConflict,
		"not_found":      http.StatusNotFound,
		"surprise":       http.StatusInternalServerError,
	}

	for result, status := range tests {
		t.Run(result, func(t *testing.T) {
			store := mocks.NewMockStorage(t)
			expectJob(store, runningJob())
			expectPut(store, result)

			w := put(t, newRouter(store), "/api/v1/jobs/default/hello/artifacts/a.txt", uploadToken(t, 42, "default"), []byte("x"), nil)
			assert.Equal(t, status, w.Code)
		})
	}
}

func TestListJobArtifacts(t *testing.T) {
	store := mocks.NewMockStorage(t)
	allowRead(store)
	expectJob(store, runningJob())
	store.On("GenericQuery", storage.JOB_ARTIFACT_TABLE, "name,content_type,size,sha256,created_at,updated_at",
		[]storage.Filter{{Column: "job_id", Operator: "eq", Value: "42"}}, mock.Anything).Run(func(args mock.Arguments) {
		*args.Get(3).(*[]v1.JobArtifact) = []v1.JobArtifact{{Name: "z.json", Size: 2}, {Name: "a.csv", Size: 1}}
	}).Return(nil)

	w := httptest.NewRecorder()
	newRouter(store).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/default/hello/artifacts", nil))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var got []v1.JobArtifact
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Len(t, got, 2)
	assert.Equal(t, "a.csv", got[0].Name)
	assert.Equal(t, "z.json", got[1].Name)
}

func TestGetJobArtifact(t *testing.T) {
	store := mocks.NewMockStorage(t)
	allowRead(store)
	expectJob(store, runningJob())

	content := []byte("<script>alert(1)</script>")
	store.On("GenericQuery", storage.JOB_ARTIFACT_TABLE, "content_type,sha256,data", []storage.Filter{
		{Column: "job_id", Operator: "eq", Value: "42"}, {Column: "name", Operator: "eq", Value: "page.html"},
	}, mock.Anything).Run(func(args mock.Arguments) {
		*args.Get(3).(*[]artifactContent) = []artifactContent{{ContentType: "text/html", SHA256: sha(content), Data: `\x` + hex.EncodeToString(content)}}
	}).Return(nil)

	w := httptest.NewRecorder()
	newRouter(store).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/default/hello/artifacts/page.html", nil))

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, content, w.Body.Bytes())
	assert.Equal(t, "text/html", w.Header().Get("Content-Type"))
	assert.Equal(t, `attachment; filename="page.html"`, w.Header().Get("Content-Disposition"))
	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, sha(content), w.Header().Get("Content-SHA256"))
}

func TestGetJobArtifact_NotFound(t *testing.T) {
	store := mocks.NewMockStorage(t)
	allowRead(store)
	expectJob(store, runningJob())
	store.On("GenericQuery", storage.JOB_ARTIFACT_TABLE, mock.Anything, mock.Anything, mock.Anything).Return(nil)

	w := httptest.NewRecorder()
	newRouter(store).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/default/hello/artifacts/missing.txt", nil))

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "artifact not found", errorOf(t, w))
}

func TestJobArtifactReads_RequireReadPermission(t *testing.T) {
	for _, path := range []string{"/api/v1/jobs/other-workspace/hello/artifacts", "/api/v1/jobs/other-workspace/hello/artifacts/a.txt"} {
		t.Run(path, func(t *testing.T) {
			store := mocks.NewMockStorage(t)
			store.On("CallDatabaseFunction", "has_permission", map[string]interface{}{
				"user_uuid": "user-123", "required_permission": "job:read", "workspace": "other-workspace",
			}, mock.Anything).Return(nil).Once()

			w := httptest.NewRecorder()
			newRouter(store).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))

			assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
			store.AssertNotCalled(t, "ListJob", mock.Anything)
		})
	}
}

func TestJobArtifactUpload_DoesNotUseUserAuth(t *testing.T) {
	gin.SetMode(gin.TestMode)

	store := mocks.NewMockStorage(t)
	expectJob(store, runningJob())
	expectPut(store, "ok")

	rejectAll := func(c *gin.Context) { c.AbortWithStatus(http.StatusUnauthorized) }
	router := gin.New()
	RegisterJobArtifactRoutes(router.Group("/api/v1"), []gin.HandlerFunc{rejectAll}, &Dependencies{Storage: store, JwtSecret: testSecret})

	w := put(t, router, "/api/v1/jobs/default/hello/artifacts/a.txt", uploadToken(t, 42, "default"), []byte("x"), nil)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())

	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/default/hello/artifacts", nil))
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
