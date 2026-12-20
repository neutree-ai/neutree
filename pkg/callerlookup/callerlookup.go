// Package callerlookup reads PostgREST rows as the caller of an API request,
// so row-level security limits the result to rows the caller can see.
//
// Handlers that check a write against stored rows before forwarding it must
// read those rows this way: a row the caller cannot see then looks the same as
// a row that does not exist.
package callerlookup

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

// PostgrestTokenKey is the gin context key under which the auth middleware
// stores the PostgREST token it minted for an API key caller.
const PostgrestTokenKey = "postgrest_token"

// PostgrestToken returns the token stored under PostgrestTokenKey.
func PostgrestToken(c *gin.Context) (string, bool) {
	token, exists := c.Get(PostgrestTokenKey)
	if !exists {
		return "", false
	}

	tokenStr, ok := token.(string)

	return tokenStr, ok
}

// reservedParams are the PostgREST query params that do not filter rows.
var reservedParams = map[string]struct{}{
	"select":      {},
	"order":       {},
	"limit":       {},
	"offset":      {},
	"columns":     {},
	"on_conflict": {},
}

// IsReservedParam reports whether key is a PostgREST query param that does
// not filter rows.
func IsReservedParam(key string) bool {
	_, reserved := reservedParams[key]
	return reserved
}

// RowFilters returns the params of query that filter rows, logic trees included.
func RowFilters(query url.Values) url.Values {
	filters := url.Values{}

	for key, values := range query {
		if !IsReservedParam(key) {
			filters[key] = values
		}
	}

	return filters
}

// AuthModifier sets the Authorization PostgREST sees for the caller of c: the
// token the auth middleware minted for an API key, otherwise the caller's own
// bearer token as received. It must run after the auth middleware.
func AuthModifier(c *gin.Context) func(*http.Request) {
	return func(req *http.Request) {
		if postgrestToken, exists := PostgrestToken(c); exists && postgrestToken != "" {
			req.Header.Set("Authorization", "Bearer "+postgrestToken)
			return
		}

		if c.Request == nil {
			return
		}

		if auth := c.Request.Header.Get("Authorization"); auth != "" {
			req.Header.Set("Authorization", auth)
		}
	}
}

var client = &http.Client{Timeout: 30 * time.Second}

// Error means the rows could not be read.
type Error struct {
	Table string
	// Status is PostgREST's response status, 0 when no response came back.
	Status int
	Err    error
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s lookup returned status %d", e.Table, e.Status)
	}

	return fmt.Sprintf("%s lookup failed: %v", e.Table, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Rows reads, as the caller of c, the selectCols of the rows of table that
// match filters, a set of PostgREST row filters such as RowFilters returns.
// storageURL is the PostgREST base URL. limit <= 0 returns every matching row.
// Errors are *Error.
func Rows[T any](
	c *gin.Context, storageURL, table, selectCols string, filters url.Values, limit int,
) ([]T, error) {
	query := url.Values{}
	for key, values := range filters {
		query[key] = values
	}

	query.Set("select", selectCols)

	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}

	req, err := http.NewRequestWithContext(
		c.Request.Context(), http.MethodGet, fmt.Sprintf("%s/%s?%s", storageURL, table, query.Encode()), nil,
	)
	if err != nil {
		return nil, &Error{Table: table, Err: err}
	}

	AuthModifier(c)(req)
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, &Error{Table: table, Err: err}
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &Error{Table: table, Status: resp.StatusCode, Err: err}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &Error{Table: table, Status: resp.StatusCode}
	}

	var rows []T
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, &Error{Table: table, Status: resp.StatusCode, Err: err}
	}

	return rows, nil
}
