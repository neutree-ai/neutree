package alerts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/internal/alert/rules"
	"github.com/neutree-ai/neutree/internal/routes/proxies"
	"github.com/neutree-ai/neutree/pkg/storage/mocks"
)

// newRuleRouter serves the rule list behind a stand-in for the auth
// middleware that sets user_id when the request carries any Authorization.
func newRuleRouter(t *testing.T, allowed bool) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	store := mocks.NewMockStorage(t)
	store.On("CallDatabaseFunction", "has_permission", mock.MatchedBy(func(params map[string]interface{}) bool {
		return params["user_uuid"] == "user-1" && params["required_permission"] == "alert:read"
	}), mock.Anything).Run(func(args mock.Arguments) {
		*args.Get(2).(*bool) = allowed
	}).Return(nil).Maybe()

	auth := func(c *gin.Context) {
		if c.GetHeader("Authorization") == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}

		c.Set("user_id", "user-1")
		c.Next()
	}

	r := gin.New()
	RegisterRuleRoutes(r.Group("/api/v1"), []gin.HandlerFunc{auth}, &proxies.Dependencies{Storage: store})

	return r
}

func getRules(r *gin.Engine, authorization string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/api/v1/alert-rules", nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}

	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	return w
}

func TestListRules(t *testing.T) {
	w := getRules(newRuleRouter(t, true), "Bearer t")
	require.Equal(t, http.StatusOK, w.Code)

	var got []alert.RuleInfo
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, rules.Builtin(), got)

	require.Len(t, got, 1)
	assert.Equal(t, "endpoint-unavailable", got[0].Name)
	assert.Equal(t, int64(60), got[0].IntervalSeconds)
	assert.Equal(t, map[string]int64{"failure_threshold": 3, "timeout_seconds": 30, "recheck_interval_seconds": 15}, got[0].Params)

	names := []string{}
	for _, a := range got[0].Alerts {
		names = append(names, a.AlertName)
		assert.Equal(t, "critical", a.Severity)
	}

	assert.Equal(t, []string{"EndpointUnavailable", "GatewayUnreachable"}, names)
	assert.Equal(t, []string{"workspace", "endpoint"}, got[0].Alerts[0].Labels)
	assert.Equal(t, []string{}, got[0].Alerts[1].Labels)

	// The contract the UI builds on: identifiers and parameters only.
	var raw []map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
	assert.ElementsMatch(t, []string{"name", "interval_seconds", "params", "alerts"}, mapKeys(raw[0]))

	for _, a := range raw[0]["alerts"].([]any) {
		assert.ElementsMatch(t, []string{"alertname", "severity", "labels"}, mapKeys(a.(map[string]any)))
	}
}

func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	return out
}

func TestListRulesRequiresAuth(t *testing.T) {
	assert.Equal(t, http.StatusUnauthorized, getRules(newRuleRouter(t, true), "").Code)
}

func TestListRulesRequiresAlertRead(t *testing.T) {
	w := getRules(newRuleRouter(t, false), "Bearer t")
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Contains(t, w.Body.String(), "alert:read")
}
