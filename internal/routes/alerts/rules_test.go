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
	w := getRules(newRuleRouter(t, true), "Bearer sk_x")
	require.Equal(t, http.StatusOK, w.Code)

	var got []alert.RuleInfo
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, rules.Builtin(), got)

	require.Len(t, got, 1)
	assert.Equal(t, "endpoint-unavailable", got[0].Name)
	assert.Equal(t, "core:endpoint-unavailable", got[0].Source)
	assert.Equal(t, int64(60), got[0].IntervalSeconds)

	names := []string{}
	for _, a := range got[0].Alerts {
		names = append(names, a.AlertName)
		assert.Equal(t, "critical", a.Severity)
	}

	assert.Equal(t, []string{"EndpointUnavailable", "GatewayUnreachable"}, names)
	assert.Contains(t, got[0].Alerts[0].FireCondition, "3 consecutive probes")
}

func TestListRulesRequiresAuth(t *testing.T) {
	assert.Equal(t, http.StatusUnauthorized, getRules(newRuleRouter(t, true), "").Code)
}

func TestListRulesRequiresAlertRead(t *testing.T) {
	w := getRules(newRuleRouter(t, false), "Bearer sk_x")
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Contains(t, w.Body.String(), "alert:read")
}
