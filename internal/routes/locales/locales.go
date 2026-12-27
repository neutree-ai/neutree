// Package locales serves the message catalog the server renders text from,
// so the console offers and previews the same locales.
package locales

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/pkg/i18n"
)

type response struct {
	Fallback string        `json:"fallback"`
	Locales  []i18n.Locale `json:"locales"`
}

// RegisterLocaleRoutes serves GET /locales to any signed-in caller; the
// catalog holds no data of its own.
func RegisterLocaleRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc) {
	localeGroup := group.Group("/locales")
	localeGroup.Use(middlewares...)

	localeGroup.GET("", handleListLocales)
}

func handleListLocales(c *gin.Context) {
	body, err := json.Marshal(response{Fallback: i18n.Fallback, Locales: i18n.Locales()})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"message": "failed to encode the locales"})
		return
	}

	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`

	c.Header("ETag", etag)
	c.Header("Cache-Control", "no-cache")

	if matches(c.GetHeader("If-None-Match"), etag) {
		c.Status(http.StatusNotModified)
		return
	}

	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
}

func matches(ifNoneMatch, etag string) bool {
	for _, tag := range strings.Split(ifNoneMatch, ",") {
		tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/")
		if tag == etag || tag == "*" {
			return true
		}
	}

	return false
}
