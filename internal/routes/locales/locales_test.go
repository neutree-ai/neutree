package locales

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListLocales(t *testing.T) {
	gin.SetMode(gin.TestMode)

	router := gin.New()
	RegisterLocaleRoutes(router.Group("/api/v1"), nil)

	get := func(ifNoneMatch string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/locales", nil)
		if ifNoneMatch != "" {
			req.Header.Set("If-None-Match", ifNoneMatch)
		}

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		return rec
	}

	rec := get("")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))

	etag := rec.Header().Get("ETag")
	require.NotEmpty(t, etag)

	var body struct {
		Fallback string `json:"fallback"`
		Locales  []struct {
			Code       string         `json:"code"`
			NativeName string         `json:"nativeName"`
			Messages   map[string]any `json:"messages"`
		} `json:"locales"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "en-US", body.Fallback)
	require.NotEmpty(t, body.Locales)
	assert.Equal(t, "en-US", body.Locales[0].Code)
	assert.Equal(t, "English", body.Locales[0].NativeName)
	assert.Contains(t, body.Locales[0].Messages, "alert")
	assert.NotContains(t, body.Locales[0].Messages, "nativeName")

	assert.Equal(t, etag, get("").Header().Get("ETag"), "the ETag is stable")

	rec = get(`"other", W/` + etag)
	assert.Equal(t, http.StatusNotModified, rec.Code)
	assert.Empty(t, rec.Body.String())

	assert.Equal(t, http.StatusOK, get(`"other"`).Code)
}
