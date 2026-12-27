package callerlookup

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func callerContext(authHeader, postgrestToken string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPatch, "/api/v1/endpoints", nil)

	if authHeader != "" {
		c.Request.Header.Set("Authorization", authHeader)
	}

	if postgrestToken != "" {
		c.Set("postgrest_token", postgrestToken)
	}

	return c
}

func TestRowFilters(t *testing.T) {
	query := url.Values{
		"metadata->>name": {"eq.a"},
		"or":              {"(id.eq.1,id.eq.2)"},
		"select":          {"*"},
		"limit":           {"1"},
		"order":           {"id"},
		"offset":          {"0"},
		"columns":         {"spec"},
		"on_conflict":     {"id"},
	}

	assert.Equal(t, url.Values{
		"metadata->>name": {"eq.a"},
		"or":              {"(id.eq.1,id.eq.2)"},
	}, RowFilters(query))
}

func TestAuthModifier(t *testing.T) {
	t.Run("uses the token minted for an API key", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		AuthModifier(callerContext("sk_key", "minted"))(req)
		assert.Equal(t, "Bearer minted", req.Header.Get("Authorization"))
	})

	t.Run("forwards the caller's bearer token", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		AuthModifier(callerContext("Bearer session", ""))(req)
		assert.Equal(t, "Bearer session", req.Header.Get("Authorization"))
	})
}

func TestRows(t *testing.T) {
	type row struct {
		ID int `json:"id"`
	}

	t.Run("queries the table as the caller", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/clusters", r.URL.Path)
			assert.Equal(t, "Bearer minted", r.Header.Get("Authorization"))
			assert.Equal(t, "eq.a", r.URL.Query().Get("metadata->>name"))
			assert.Equal(t, "id", r.URL.Query().Get("select"))
			assert.Equal(t, "2", r.URL.Query().Get("limit"))
			_, _ = w.Write([]byte(`[{"id":1},{"id":2}]`))
		}))
		defer server.Close()

		rows, err := Rows[row](callerContext("sk_key", "minted"), server.URL, "clusters", "id",
			url.Values{"metadata->>name": {"eq.a"}}, 2)
		require.NoError(t, err)
		assert.Equal(t, []row{{ID: 1}, {ID: 2}}, rows)
	})

	t.Run("omits the limit when it is not positive", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.False(t, r.URL.Query().Has("limit"))
			_, _ = w.Write([]byte(`[]`))
		}))
		defer server.Close()

		rows, err := Rows[row](callerContext("Bearer session", ""), server.URL, "clusters", "id", nil, 0)
		require.NoError(t, err)
		assert.Empty(t, rows)
	})

	t.Run("reports a non-2xx status", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer server.Close()

		_, err := Rows[row](callerContext("Bearer expired", ""), server.URL, "clusters", "id", nil, 2)

		var lookupErr *Error
		require.True(t, errors.As(err, &lookupErr))
		assert.Equal(t, "clusters", lookupErr.Table)
		assert.Equal(t, http.StatusUnauthorized, lookupErr.Status)
	})
}
