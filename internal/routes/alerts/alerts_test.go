package alerts

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/internal/routes/proxies"
)

type postgrestCall struct {
	path, auth string
	body       map[string]interface{}
}

// newRouter serves the ingest route behind a stand-in for the auth
// middleware: it refuses a request without a bare sk_ key and otherwise sets
// the PostgREST token the real middleware mints for an API key.
func newRouter(t *testing.T, status int, response string) (*gin.Engine, *[]postgrestCall) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var calls []postgrestCall

	pg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)

		call := postgrestCall{path: r.URL.Path, auth: r.Header.Get("Authorization")}
		require.NoError(t, json.Unmarshal(raw, &call.body))
		calls = append(calls, call)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(response))
	}))
	t.Cleanup(pg.Close)

	auth := func(c *gin.Context) {
		if !strings.HasPrefix(c.GetHeader("Authorization"), "sk_") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}

		c.Set("postgrest_token", "minted-token")
		c.Next()
	}

	r := gin.New()
	RegisterIngestRoutes(r.Group("/api/v1"), []gin.HandlerFunc{auth}, &proxies.Dependencies{StorageAccessURL: pg.URL})

	return r, &calls
}

// closeNotifyRecorder lets httputil.ReverseProxy run against a recorder.
type closeNotifyRecorder struct {
	*httptest.ResponseRecorder
}

func (r *closeNotifyRecorder) CloseNotify() <-chan bool {
	return make(chan bool)
}

func post(r *gin.Engine, authorization, body string) *closeNotifyRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/alertmanager/api/v2/alerts", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}

	w := &closeNotifyRecorder{httptest.NewRecorder()}
	r.ServeHTTP(w, req)

	return w
}

const vmalertBody = `[{
	"labels": {"alertname": "HighLatency", "workspace": "default", "endpoint": "qwen"},
	"annotations": {"summary": "p99 over 5s"},
	"startsAt": "2026-12-14T08:00:00+08:00",
	"generatorURL": "http://vmalert:8880/vmalert/alert?group_id=1"
}]`

func TestIngestForwardsToRPCWithCallerIdentity(t *testing.T) {
	r, calls := newRouter(t, http.StatusOK, `{"created":1,"refreshed":0,"resolved":0,"ignored":0}`)

	w := post(r, "Bearer sk_abc", vmalertBody)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	require.Len(t, *calls, 1)
	call := (*calls)[0]
	assert.Equal(t, "/rpc/ingest_alerts", call.path)
	assert.Equal(t, "Bearer minted-token", call.auth)
	assert.Equal(t, alert.SourceExternal, call.body["p_source"])

	records := call.body["p_alerts"].([]interface{})
	require.Len(t, records, 1)

	rec := records[0].(map[string]interface{})
	assert.Equal(t, alert.Fingerprint(map[string]string{
		"alertname": "HighLatency", "workspace": "default", "endpoint": "qwen",
	}), rec["fingerprint"])
	assert.Equal(t, "2026-12-14T00:00:00Z", rec["starts_at"])
	assert.NotContains(t, rec, "ends_at")
	assert.Equal(t, "http://vmalert:8880/vmalert/alert?group_id=1", rec["generator_url"])
}

func TestIngestRejections(t *testing.T) {
	r, calls := newRouter(t, http.StatusOK, `{}`)

	assert.Equal(t, http.StatusUnauthorized, post(r, "", vmalertBody).Code)
	assert.Equal(t, http.StatusUnauthorized, post(r, "Basic x", vmalertBody).Code)
	assert.Equal(t, http.StatusBadRequest, post(r, "sk_abc", `{"labels":{}}`).Code, "not an array")
	assert.Equal(t, http.StatusBadRequest, post(r, "sk_abc", `[{"labels":{"workspace":"default"}}]`).Code, "no alertname")
	assert.Empty(t, *calls, "nothing invalid reaches the database")
}

func TestIngestPassesDatabaseErrorsThrough(t *testing.T) {
	r, _ := newRouter(t, http.StatusForbidden,
		`{"code":"10350","message":"permission denied: alert:create is required"}`)

	w := post(r, "sk_abc", vmalertBody)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Contains(t, w.Body.String(), "10350")
}

func TestAcceptBearerAPIKey(t *testing.T) {
	gin.SetMode(gin.TestMode)

	cases := map[string]string{
		"Bearer sk_abc":   "sk_abc",
		"sk_abc":          "sk_abc",
		"Bearer eyJhbGci": "Bearer eyJhbGci",
		"":                "",
	}

	for in, want := range cases {
		r := gin.New()
		r.Use(AcceptBearerAPIKey)

		var got string
		r.GET("/", func(c *gin.Context) { got = c.GetHeader("Authorization") })

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if in != "" {
			req.Header.Set("Authorization", in)
		}

		r.ServeHTTP(httptest.NewRecorder(), req)
		assert.Equal(t, want, got, "input %q", in)
	}
}
