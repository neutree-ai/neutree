package system

import (
	"context"
	"encoding/json"
	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/clustercache"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// createTestContext creates a test context for testing
func createTestContext(method, path string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	req := httptest.NewRequest(method, path, nil)
	c.Request = req

	return c, w
}

// TestHandleSystemInfo_WithVersion tests system info with version configured
func TestHandleSystemInfo_WithVersion(t *testing.T) {
	deps := &Dependencies{
		Version: "v1.2.3",
	}

	c, w := createTestContext("GET", "/api/v1/system/info")

	handler := handleSystemInfo(deps)
	handler(c)

	assert.Equal(t, http.StatusOK, w.Code)

	var response SystemInfo
	err := json.Unmarshal(w.Body.Bytes(), &response)
	assert.NoError(t, err)
	assert.Equal(t, "v1.2.3", response.Version)
	assert.NotContains(t, w.Body.String(), `"grafana_url"`)
}

func TestCacheCapabilityDefaultsOff(t *testing.T) {
	for _, names := range [][]string{{}, {"example"}} {
		providers := &clustercache.Providers{}
		for _, name := range names {
			require.NoError(t, providers.Register(name, &systemTestCacheProvider{}))
		}
		router := gin.New()
		router.GET("/info", handleSystemInfo(&Dependencies{ClusterCacheProviders: providers}))
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/info", nil))
		var info SystemInfo
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &info))
		require.Equal(t, names, info.Capabilities.ClusterCacheProviders)
	}
}

type systemTestCacheProvider struct{}

func (*systemTestCacheProvider) Validate(*v1.Cluster, *v1.Cluster) error                { return nil }
func (*systemTestCacheProvider) Reconcile(context.Context, *clustercache.Context) error { return nil }
func (*systemTestCacheProvider) Delete(context.Context, *clustercache.Context) error    { return nil }
