// Package billing serves costs: the usage the caller may read, priced with
// pkg/billing against the metering switches and price versions.
package billing

import (
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/pkg/client"
	"github.com/neutree-ai/neutree/pkg/costcsv"
)

// Dependencies of the cost routes.
type Dependencies struct {
	// Storage reads the billing tables.
	Storage pricingReader
	// StorageAccessURL is PostgREST, called with the caller's credentials.
	StorageAccessURL string
}

// Error codes; billing uses 10350-10359.
const (
	codeBadQuery    = "10357"
	codeQueryFailed = "10358"
)

// utf8BOM lets spreadsheet apps (Excel) detect UTF-8 and show CJK text right.
const utf8BOM = "\xEF\xBB\xBF"

// RegisterBillingRoutes mounts the cost routes. Who sees which usage is up to
// the RPC, as in the usage center, so no permission middleware is added.
func RegisterBillingRoutes(group *gin.RouterGroup, middlewares []gin.HandlerFunc, deps *Dependencies) {
	cost := group.Group("/billing/cost")
	cost.Use(middlewares...)

	cost.GET("", handleSummary(deps))
	cost.GET("/detail", handleDetail(deps))
	cost.GET("/export", handleExport(deps))
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

func badQuery(c *gin.Context, message, hint string) {
	c.JSON(http.StatusBadRequest, apiError{Code: codeBadQuery, Message: message, Hint: hint})
}

// fail reports err; a PostgREST client error is passed on unchanged.
func fail(c *gin.Context, err error) {
	var up *upstreamError
	if errors.As(err, &up) && up.status >= 400 && up.status < 500 {
		c.Data(up.status, "application/json", up.body)
		return
	}

	klog.Errorf("billing: cost query: %v", err)
	c.JSON(http.StatusBadGateway, apiError{Code: codeQueryFailed, Message: "cost query failed",
		Hint: "Retry later; the server log has the cause"})
}

// costQuery is client.CostQuery after validation.
type costQuery struct {
	client.CostQuery
}

func parseQuery(c *gin.Context) (costQuery, bool) {
	q := costQuery{client.CostQuery{
		Workspace: c.Query("workspace"), From: c.Query("from"), To: c.Query("to"),
		Dimension: c.Query("dimension"), WithinDim: c.Query("within_dim"),
		EndpointType: c.Query("endpoint_type"), EndpointName: c.Query("endpoint_name"), Model: c.Query("model"),
		Team: c.Query("team"), OrgUnit: c.Query("org_unit"),
		UserID: c.Query("user_id"), ServiceAccountID: c.Query("service_account_id"),
	}}

	from, err1 := time.Parse(dateLayout, q.From)
	to, err2 := time.Parse(dateLayout, q.To)

	if err1 != nil || err2 != nil || from.After(to) {
		badQuery(c, "from and to are required dates, from not after to", "Pass from=YYYY-MM-DD&to=YYYY-MM-DD, both inclusive")
		return q, false
	}

	for _, d := range []string{q.Dimension, q.WithinDim} {
		if d != "" && !slices.Contains(client.CostDimensions, d) {
			badQuery(c, fmt.Sprintf("unknown dimension %q", d), "Use one of "+strings.Join(client.CostDimensions, ", "))
			return q, false
		}
	}

	key, hasKey := c.GetQuery("within_key")
	if (q.WithinDim != "") != hasKey || (q.WithinDim != "" && q.WithinDim == q.Dimension) {
		badQuery(c, "within_dim and within_key go together, on another dimension than dimension",
			"Pass both to drill into one key, and a different dimension or none")
		return q, false
	}

	q.WithinKey = key

	if q.EndpointType != "" && q.EndpointType != "endpoint" && q.EndpointType != "external-endpoint" {
		badQuery(c, "endpoint_type must be endpoint or external-endpoint", "Leave it empty for both")
		return q, false
	}

	for name, id := range map[string]string{"user_id": q.UserID, "service_account_id": q.ServiceAccountID} {
		if id != "" && uuid.Validate(id) != nil {
			badQuery(c, name+" must be a UUID", "Pass the id of the user or application")
			return q, false
		}
	}

	if v := c.Query("direct"); v != "" {
		direct, err := strconv.ParseBool(v)
		if err != nil {
			badQuery(c, "direct must be true or false",
				"Pass direct=true with org_unit for its own usage, or without for the users under no department")
			return q, false
		}

		q.Direct = direct
	}

	if v := c.Query("top"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			badQuery(c, "top must be a positive integer", fmt.Sprintf("Use 1 to %d", client.MaxCostTrendTop))
			return q, false
		}

		q.Top = min(n, client.MaxCostTrendTop)
	}

	return q, true
}

func (q costQuery) scope() client.CostScope {
	return client.CostScope{Workspace: q.Workspace, From: q.From, To: q.To,
		Dimension: q.Dimension, WithinDim: q.WithinDim, WithinKey: q.WithinKey,
		Team: q.Team, OrgUnit: q.OrgUnit, Direct: q.Direct, UserID: q.UserID, ServiceAccountID: q.ServiceAccountID}
}

// lastUsageDate is set only when the range has no usage: the empty state.
func lastUsageDate(c *gin.Context, deps *Dependencies, q costQuery, total client.CostTotals) (*string, error) {
	if total.LedgerRows > 0 {
		return nil, nil
	}

	return fetchLastUsageDate(c, deps, q)
}

func handleSummary(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := parseQuery(c)
		if !ok {
			return
		}

		rows, err := fetchUsage(c, deps, q, q.Dimension)
		if err != nil {
			fail(c, err)
			return
		}

		// A row counts once per Team, so the Team keys do not add up to the total.
		totalRows := rows

		if q.Dimension == client.CostDimTeam {
			if totalRows, err = fetchUsage(c, deps, q, ""); err != nil {
				fail(c, err)
				return
			}
		}

		p, err := loadPricing(deps.Storage, append(slices.Clip(rows), totalRows...))
		if err != nil {
			fail(c, err)
			return
		}

		_, byKey, err := summarize(rows, p)
		if err != nil {
			fail(c, err)
			return
		}

		total, _, err := summarize(totalRows, p)
		if err != nil {
			fail(c, err)
			return
		}

		last, err := lastUsageDate(c, deps, q, total)
		if err != nil {
			fail(c, err)
			return
		}

		out := client.CostSummaryResponse{CostScope: q.scope(), Total: total, LastUsageDate: last, Rows: byKey}

		if q.Top > 0 {
			if out.Trend, err = trend(rows, p, q.Top); err != nil {
				fail(c, err)
				return
			}
		}

		c.JSON(http.StatusOK, out)
	}
}

// totalOf is the whole query's total, with the last usage date when empty.
func totalOf(c *gin.Context, deps *Dependencies, q costQuery) (*client.CostTotals, *string, error) {
	lines, err := fetchUsage(c, deps, q, "")
	if err != nil {
		return nil, nil, err
	}

	p, err := loadPricing(deps.Storage, lines)
	if err != nil {
		return nil, nil, err
	}

	total, _, err := summarize(lines, p)
	if err != nil {
		return nil, nil, err
	}

	last, err := lastUsageDate(c, deps, q, total)

	return &total, last, err
}

// detailPage prices one page. The RPC pages by line, so a page reads only its
// own days; pricing needs nothing beyond the page's targets and days.
func detailPage(c *gin.Context, deps *Dependencies, q costQuery, limit int, after []string) ([]client.CostDetailRow, string, error) {
	lines, err := fetchPage(c, deps, q, q.Dimension, limit+1, after)
	if err != nil {
		return nil, "", err
	}

	next := ""

	if len(lines) > limit {
		lines = lines[:limit]
		next = encodeCursor(lines[limit-1])
	}

	p, err := loadPricing(deps.Storage, lines)
	if err != nil {
		return nil, "", err
	}

	rows, err := detail(lines, p)

	return rows, next, err
}

func handleDetail(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := parseQuery(c)
		if !ok {
			return
		}

		limit, after, ok := parsePage(c)
		if !ok {
			return
		}

		rows, next, err := detailPage(c, deps, q, limit, after)
		if err != nil {
			fail(c, err)
			return
		}

		out := client.CostDetailResponse{CostScope: q.scope(), Rows: rows, NextCursor: next}

		if after == nil {
			if out.Total, out.LastUsageDate, err = totalOf(c, deps, q); err != nil {
				fail(c, err)
				return
			}
		}

		c.JSON(http.StatusOK, out)
	}
}

// handleExport streams the detail as CSV, page by page.
func handleExport(deps *Dependencies) gin.HandlerFunc {
	return func(c *gin.Context) {
		q, ok := parseQuery(c)
		if !ok {
			return
		}

		// The first page comes before any header, so its failure is a normal error.
		rows, next, err := detailPage(c, deps, q, client.CostDetailMaxLimit, nil)
		if err != nil {
			fail(c, err)
			return
		}

		ws := q.Workspace
		if ws == "" {
			ws = "all"
		}

		filename := fmt.Sprintf("cost-%s-%s-%s.csv", safeFilenamePart(ws), q.From, q.To)

		c.Header("Content-Type", "text/csv; charset=utf-8")
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
		c.Header("X-Content-Type-Options", "nosniff")
		c.Status(http.StatusOK)

		cw, err := newCSV(c.Writer)

		for err == nil {
			if err = writeRows(cw, rows); err != nil || next == "" || c.Request.Context().Err() != nil {
				break
			}

			c.Writer.Flush()

			after, _ := decodeCursor(next)
			rows, next, err = detailPage(c, deps, q, client.CostDetailMaxLimit, after)
		}

		if err != nil {
			klog.Errorf("billing: cost export: %v", err)
		}
	}
}

func newCSV(w io.Writer) (*csv.Writer, error) {
	if _, err := io.WriteString(w, utf8BOM); err != nil {
		return nil, err
	}

	cw := csv.NewWriter(w)

	return cw, cw.Write(costcsv.Header)
}

func writeRows(cw *csv.Writer, rows []client.CostDetailRow) error {
	for i := range rows {
		if err := cw.Write(costcsv.Row(rows[i])); err != nil {
			return err
		}
	}

	cw.Flush()

	return cw.Error()
}

// parsePage reads limit (default and cap in pkg/client) and cursor.
func parsePage(c *gin.Context) (int, []string, bool) {
	limit := client.CostDetailDefaultLimit

	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			badQuery(c, "limit must be a positive integer", fmt.Sprintf("Use 1 to %d", client.CostDetailMaxLimit))
			return 0, nil, false
		}

		limit = min(n, client.CostDetailMaxLimit)
	}

	var after []string

	if v := c.Query("cursor"); v != "" {
		var ok bool
		if after, ok = decodeCursor(v); !ok {
			badQuery(c, "cursor is not one this API returned", "Pass next_cursor of the previous page as is")
			return 0, nil, false
		}
	}

	return limit, after, true
}

// A cursor is the sort key of the last line of a page.
func encodeCursor(l costLine) string {
	b, _ := json.Marshal([]string{l.Date, l.Workspace, l.EndpointType, l.EndpointName, l.Model, costLineKey(l)})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(v string) ([]string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return nil, false
	}

	var after []string
	if json.Unmarshal(b, &after) != nil || len(after) != 6 {
		return nil, false
	}

	if _, err := time.Parse(dateLayout, after[0]); err != nil {
		return nil, false
	}

	return after, true
}

func costLineKey(l costLine) string {
	if l.DimKey == nil {
		return ""
	}

	return *l.DimKey
}

// safeFilenamePart keeps a value from breaking out of the quoted
// Content-Disposition filename.
func safeFilenamePart(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		default:
			return '_'
		}
	}, s)
}
