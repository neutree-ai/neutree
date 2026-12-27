package billing

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/pkg/client"
	"github.com/neutree-ai/neutree/pkg/costcsv"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// fakePostgREST serves the cost RPCs from canned rows, by p_dimension.
type fakePostgREST struct {
	mu      sync.Mutex
	rows    map[string]string // p_dimension ("" for none) -> JSON rows
	last    string            // JSON body of get_cost_last_usage_date
	status  int
	body    string
	calls   []map[string]any
	auths   []string
	lastHit int
}

func (f *fakePostgREST) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var params map[string]any
	_ = json.NewDecoder(r.Body).Decode(&params)
	f.auths = append(f.auths, r.Header.Get("Authorization"))

	if f.status != 0 {
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.body)

		return
	}

	switch r.URL.Path {
	case "/rpc/get_cost_usage":
		f.calls = append(f.calls, params)
		dim, _ := params["p_dimension"].(string)

		_, _ = io.WriteString(w, page(f.rows[dim], params))
	case "/rpc/get_cost_last_usage_date":
		f.lastHit++
		_, _ = io.WriteString(w, f.last)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// fakeStorage serves the billing tables from JSON, as PostgREST would.
type fakeStorage struct {
	metered, prices string
	filters         [][]storage.Filter
}

func (s *fakeStorage) GenericQuery(table, _ string, filters []storage.Filter, result interface{}) error {
	s.filters = append(s.filters, filters)

	body := s.metered
	if table == "billing_price_versions" {
		body = s.prices
	}

	return json.Unmarshal([]byte(body), result)
}

func newTestServer(t *testing.T, pg *fakePostgREST, st *fakeStorage, mw ...gin.HandlerFunc) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	srv := httptest.NewServer(pg)
	t.Cleanup(srv.Close)

	e := gin.New()
	RegisterBillingRoutes(e.Group("/api/v1"), mw, &Dependencies{Storage: st, StorageAccessURL: srv.URL})

	return e
}

func get(t *testing.T, e *gin.Engine, url string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer session-token")

	w := httptest.NewRecorder()
	e.ServeHTTP(w, req)

	return w
}

// row builds the part of a get_cost_usage line with (valid) or without a
// usable cache count.
func row(date, ws, typ, ep, model string, key any, valid bool, ledger, total, prompt, completion int64, cache any) map[string]any {
	return map[string]any{
		"date": date, "workspace": ws, "endpoint_type": typ, "endpoint_name": ep, "model": model,
		"dim_key": key, "valid": valid, "ledger_rows": ledger,
		"total_tokens": total, "prompt_tokens": prompt, "completion_tokens": completion, "cache_read_tokens": cache,
	}
}

func lineKey(m map[string]any) []string {
	k, _ := m["dim_key"].(string)
	return []string{m["date"].(string), m["workspace"].(string), m["endpoint_type"].(string), m["endpoint_name"].(string), m["model"].(string), k}
}

// less orders lines the way the RPC does: usage_date DESC, then the other
// columns ASC (workspace, endpoint_type, endpoint_name, model, dim_key).
func less(a, b []string) bool {
	if a[0] != b[0] {
		return a[0] > b[0]
	}

	for i := 1; i < len(a); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}

	return false
}

// rowsJSON merges parts into lines, sorted as the RPC sorts them.
func rowsJSON(parts ...map[string]any) string {
	var lines []map[string]any

	byKey := map[string]map[string]any{}

	for _, p := range parts {
		k := strings.Join(lineKey(p), "\x00")

		l, ok := byKey[k]
		if !ok {
			l = map[string]any{"date": p["date"], "workspace": p["workspace"], "endpoint_type": p["endpoint_type"],
				"endpoint_name": p["endpoint_name"], "model": p["model"], "dim_key": p["dim_key"], "dim_label": p["dim_key"]}
			for _, f := range []string{"ledger_rows", "total_tokens", "prompt_tokens", "completion_tokens",
				"bad_cache_rows", "bad_cache_total_tokens", "bad_cache_prompt_tokens", "bad_cache_completion_tokens"} {
				l[f] = int64(0)
			}

			byKey[k] = l
			lines = append(lines, l)
		}

		for f, bad := range map[string]string{
			"ledger_rows": "bad_cache_rows", "total_tokens": "bad_cache_total_tokens",
			"prompt_tokens": "bad_cache_prompt_tokens", "completion_tokens": "bad_cache_completion_tokens",
		} {
			l[f] = l[f].(int64) + p[f].(int64)
			if !p["valid"].(bool) {
				l[bad] = l[bad].(int64) + p[f].(int64)
			}
		}

		if p["valid"].(bool) && p["cache_read_tokens"] != nil {
			prev, _ := l["cache_read_tokens"].(int64)
			l["cache_read_tokens"] = prev + int64(p["cache_read_tokens"].(int))
		}
	}

	sort.SliceStable(lines, func(i, j int) bool { return less(lineKey(lines[i]), lineKey(lines[j])) })

	b, _ := json.Marshal(lines)

	return string(b)
}

// page applies p_after and p_limit as the RPC does.
func page(body string, params map[string]any) string {
	if body == "" {
		return "[]"
	}

	var lines []map[string]any
	_ = json.Unmarshal([]byte(body), &lines)

	var after []string
	if a, ok := params["p_after"].([]any); ok {
		for _, v := range a {
			after = append(after, v.(string))
		}
	}

	out := []map[string]any{}

	for _, l := range lines {
		if after != nil && !less(after, lineKey(l)) {
			continue
		}

		if lim, ok := params["p_limit"].(float64); ok && len(out) == int(lim) {
			break
		}

		out = append(out, l)
	}

	b, _ := json.Marshal(out)

	return string(b)
}

const (
	d1 = "2026-11-01"
	d2 = "2026-11-02"
	m  = 1_000_000
)

// The Story's examples, one target each:
//
//	unified   ws/endpoint/glm/glm          8 per M
//	split     ws/endpoint/ds-a/deepseek    in 4, out 12, no cache price
//	cache     ws/endpoint/ds-b/deepseek    in 4, out 12, cache 1; same model, another endpoint
//	daily     ws/endpoint/qwen/qwen        unified 2 on d1, 3 from d2 (same day, version 3 wins over 2)
//	usd       ws/external-endpoint/oa/gpt  USD, unified 10
//	unmetered ws/endpoint/off/off          no switch
//	unpriced  ws/endpoint/new/new          metered, no version
//	stopped   ws/endpoint/stop/stop        priced on d1, disabled from d2
var (
	testMetered = `[
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"glm","model":"glm"},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"ds-a","model":"deepseek"},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"ds-b","model":"deepseek"},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"qwen","model":"qwen"},
		{"workspace":"ws","endpoint_type":"external-endpoint","endpoint_name":"oa","model":"gpt"},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"new","model":"new"},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"stop","model":"stop"}]`
	testPrices = `[
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"glm","model":"glm","version":1,"currency":"CNY","mode":"unified","unified":8,"effective_from":"2026-10-01","enabled":true},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"ds-a","model":"deepseek","version":1,"currency":"CNY","mode":"split","input":4,"output":12,"effective_from":"2026-10-01","enabled":true},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"ds-b","model":"deepseek","version":1,"currency":"CNY","mode":"split","input":4,"output":12,"cache_read":1.0,"effective_from":"2026-10-01","enabled":true},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"qwen","model":"qwen","version":1,"currency":"CNY","mode":"unified","unified":2,"effective_from":"2026-11-01","enabled":true},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"qwen","model":"qwen","version":2,"currency":"CNY","mode":"unified","unified":5,"effective_from":"2026-11-02","enabled":true},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"qwen","model":"qwen","version":3,"currency":"CNY","mode":"unified","unified":3,"effective_from":"2026-11-02","enabled":true},
		{"workspace":"ws","endpoint_type":"external-endpoint","endpoint_name":"oa","model":"gpt","version":1,"currency":"USD","mode":"unified","unified":0.000001,"effective_from":"2026-10-01","enabled":true},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"stop","model":"stop","version":1,"currency":"CNY","mode":"unified","unified":1,"effective_from":"2026-10-01","enabled":true},
		{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"stop","model":"stop","version":2,"currency":null,"mode":null,"effective_from":"2026-11-02","enabled":false}]`
)

func storyRows(key func(model string) any) string {
	return rowsJSON(
		row(d1, "ws", "endpoint", "glm", "glm", key("glm"), false, 1, 2*m, 0, 0, nil),
		row(d1, "ws", "endpoint", "ds-a", "deepseek", key("deepseek"), true, 1, 1_500_000, m, 500_000, 300_000),
		row(d1, "ws", "endpoint", "ds-b", "deepseek", key("deepseek"), true, 1, 1_500_000, m, 500_000, 300_000),
		row(d1, "ws", "endpoint", "ds-b", "deepseek", key("deepseek"), false, 2, m, m, 0, nil),
		row(d1, "ws", "endpoint", "qwen", "qwen", key("qwen"), false, 1, m, 0, 0, nil),
		row(d2, "ws", "endpoint", "qwen", "qwen", key("qwen"), false, 1, m, 0, 0, nil),
		row(d1, "ws", "external-endpoint", "oa", "gpt", key("gpt"), false, 1, 3*m, 0, 0, nil),
		row(d1, "ws", "endpoint", "off", "off", key("off"), false, 1, 7, 0, 0, nil),
		row(d1, "ws", "endpoint", "new", "new", key("new"), false, 1, 11, 0, 0, nil),
		row(d1, "ws", "endpoint", "stop", "stop", key("stop"), false, 1, m, 0, 0, nil),
		row(d2, "ws", "endpoint", "stop", "stop", key("stop"), false, 1, 13, 0, 0, nil),
	)
}

func storyServer(t *testing.T) (*gin.Engine, *fakePostgREST, *fakeStorage) {
	t.Helper()

	byModel := func(model string) any { return model }
	none := func(string) any { return nil }
	pg := &fakePostgREST{rows: map[string]string{"": storyRows(none), "model": storyRows(byModel)}, last: "null"}
	st := &fakeStorage{metered: testMetered, prices: testPrices}

	return newTestServer(t, pg, st), pg, st
}

func detailOf(t *testing.T, e *gin.Engine, query string) client.CostDetailResponse {
	t.Helper()

	w := get(t, e, "/api/v1/billing/cost/detail?"+query)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var out client.CostDetailResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))

	return out
}

func TestDetail_StoryExamples(t *testing.T) {
	e, _, _ := storyServer(t)
	out := detailOf(t, e, "workspace=ws&from=2026-11-01&to=2026-11-02")

	byTarget := map[string]client.CostDetailRow{}
	for _, r := range out.Rows {
		byTarget[r.Date+" "+r.EndpointName] = r
	}

	cases := []struct {
		name, key, status, amount string
		check                     func(t *testing.T, r client.CostDetailRow)
	}{
		{"unified: 2M at 8", d1 + " glm", "priced", "16.00000000", nil},
		{"split without a cache price: hits at the input price", d1 + " ds-a", "priced", "10.00000000", func(t *testing.T, r client.CostDetailRow) {
			assert.Equal(t, "4.00000000", r.InputAmount)
			assert.Equal(t, "0.00000000", r.CacheAmount)
			assert.Equal(t, "6.00000000", r.OutputAmount)
			assert.Equal(t, int64(700_000), r.InputTokens)
			assert.Equal(t, int64(300_000), r.CacheTokens)
			assert.Empty(t, r.Price.CacheRead)
		}},
		{"same model, another endpoint, with a cache price; degraded rows at the input price", d1 + " ds-b", "priced", "13.10000000", func(t *testing.T, r client.CostDetailRow) {
			// 0.7M*4 + 0.3M*1 + 0.5M*12 = 9.1, plus 1M*4 degraded.
			assert.Equal(t, "6.80000000", r.InputAmount)
			assert.Equal(t, "0.30000000", r.CacheAmount)
			assert.Equal(t, int64(2), r.DegradedRows)
			assert.Equal(t, int64(3), r.LedgerRows)
			assert.Equal(t, int64(1_700_000), r.InputTokens)
			assert.Equal(t, "1", r.Price.CacheRead)
		}},
		{"daily price, first day", d1 + " qwen", "priced", "2.00000000", nil},
		{"daily price, second day, last version of the day", d2 + " qwen", "priced", "3.00000000", func(t *testing.T, r client.CostDetailRow) {
			assert.Equal(t, 3, r.Price.Version)
			assert.Equal(t, d2, r.Price.EffectiveFrom)
		}},
		{"another currency", d1 + " oa", "priced", "0.00000300", func(t *testing.T, r client.CostDetailRow) {
			assert.Equal(t, "USD", r.Price.Currency)
			assert.Equal(t, "0.000001", r.Price.Unified)
		}},
		{"not metered", d1 + " off", "not_metered", "", nil},
		{"metered, never priced", d1 + " new", "unpriced", "", nil},
		{"priced before the disabling version", d1 + " stop", "priced", "1.00000000", nil},
		{"unpriced from the disabling version", d2 + " stop", "unpriced", "", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, ok := byTarget[tc.key]
			require.True(t, ok, "no row %s in %+v", tc.key, out.Rows)
			assert.Equal(t, tc.status, r.Status)
			assert.Equal(t, tc.amount, r.Amount)

			if tc.status != "priced" {
				assert.Nil(t, r.Price)
			}

			if tc.check != nil {
				tc.check(t, r)
			}
		})
	}

	assert.Equal(t, map[string]string{"CNY": "45.10000000", "USD": "0.00000300"}, out.Total.Amounts)
	assert.Equal(t, int64(7), out.Total.NotMeteredTokens)
	assert.Equal(t, int64(11+13), out.Total.UnpricedTokens)
	assert.Equal(t, int64(2), out.Total.DegradedRows)
	assert.Equal(t, int64(12), out.Total.LedgerRows)
	assert.Equal(t, out.Total.Tokens, out.Total.PricedTokens+out.Total.UnpricedTokens+out.Total.NotMeteredTokens)
	assert.Nil(t, out.LastUsageDate)
}

func TestSummary_ByDimensionAddsUpToTheTotal(t *testing.T) {
	e, pg, st := storyServer(t)

	w := get(t, e, "/api/v1/billing/cost?workspace=ws&from=2026-11-01&to=2026-11-02&dimension=model")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var out client.CostSummaryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))

	keys := map[string]client.CostSummaryRow{}
	for _, r := range out.Rows {
		keys[r.Key] = r
	}

	assert.Equal(t, map[string]string{"CNY": "23.10000000"}, keys["deepseek"].Amounts)
	assert.Equal(t, int64(2), keys["deepseek"].DegradedRows)
	assert.Equal(t, map[string]string{"USD": "0.00000300"}, keys["gpt"].Amounts)
	assert.Equal(t, int64(7), keys["off"].NotMeteredTokens)
	assert.Equal(t, int64(11), keys["new"].UnpricedTokens)
	assert.Equal(t, map[string]string{"CNY": "45.10000000", "USD": "0.00000300"}, out.Total.Amounts)
	assert.Equal(t, "model", out.Dimension)

	// One RPC call: the total is folded from the model rows.
	require.Len(t, pg.calls, 1)
	assert.Equal(t, "ws", pg.calls[0]["p_workspace"])
	assert.Equal(t, "Bearer session-token", pg.auths[0])

	require.Len(t, st.filters, 2)
	assert.Equal(t, storage.Filter{Column: "workspace", Operator: "in", Value: `("ws")`}, st.filters[0][0])
}

func TestSummary_TeamTotalCountsEachRowOnce(t *testing.T) {
	pg := &fakePostgREST{last: "null", rows: map[string]string{
		// One ledger row in two Teams.
		"team": rowsJSON(
			row(d1, "ws", "endpoint", "glm", "glm", "t1", false, 1, m, 0, 0, nil),
			row(d1, "ws", "endpoint", "glm", "glm", "t2", false, 1, m, 0, 0, nil)),
		"": rowsJSON(row(d1, "ws", "endpoint", "glm", "glm", nil, false, 1, m, 0, 0, nil)),
	}}
	e := newTestServer(t, pg, &fakeStorage{metered: testMetered, prices: testPrices})

	for _, path := range []string{"/api/v1/billing/cost", "/api/v1/billing/cost/detail"} {
		w := get(t, e, path+"?from=2026-11-01&to=2026-11-01&dimension=team")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		var out struct {
			Total client.CostTotals `json:"total"`
			Rows  []json.RawMessage `json:"rows"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))

		assert.Len(t, out.Rows, 2, path)
		assert.Equal(t, map[string]string{"CNY": "8.00000000"}, out.Total.Amounts, path)
		assert.Equal(t, int64(1), out.Total.LedgerRows, path)
	}
}

func TestQuery_PassedToTheRPC(t *testing.T) {
	e, pg, _ := storyServer(t)

	w := get(t, e, "/api/v1/billing/cost/detail?from=2026-11-01&to=2026-11-02&dimension=model"+
		"&within_dim=department&within_key=_app&endpoint_type=endpoint&endpoint_name=glm&model=glm")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// The page (one line more than the default size, to tell whether there is
	// a next one), then the total of the first page: no dimension, no paging.
	require.Len(t, pg.calls, 2)
	assert.Equal(t, map[string]any{
		"p_start_date": "2026-11-01", "p_end_date": "2026-11-02", "p_dimension": "model",
		"p_within_dim": "department", "p_within_key": "_app",
		"p_endpoint_type": "endpoint", "p_endpoint_name": "glm", "p_model": "glm",
		"p_limit": float64(client.CostDetailDefaultLimit + 1),
	}, pg.calls[0], "no workspace: every readable workspace")
	assert.NotContains(t, pg.calls[1], "p_dimension")
	assert.NotContains(t, pg.calls[1], "p_limit")
	assert.Equal(t, "_app", pg.calls[1]["p_within_key"])

	// An empty key is a key: a model may be ''.
	w = get(t, e, "/api/v1/billing/cost/detail?from=2026-11-01&to=2026-11-02&within_dim=model&within_key=")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "", pg.calls[2]["p_within_key"])
}

// detailPages walks every page of query with size limit.
func detailPages(t *testing.T, e *gin.Engine, query string, limit int) ([]client.CostDetailRow, []client.CostDetailResponse) {
	t.Helper()

	var rows []client.CostDetailRow

	var pages []client.CostDetailResponse

	cursor := ""

	for {
		q := fmt.Sprintf("%s&limit=%d", query, limit)
		if cursor != "" {
			q += "&cursor=" + cursor
		}

		p := detailOf(t, e, q)
		require.LessOrEqual(t, len(p.Rows), limit)

		pages = append(pages, p)
		rows = append(rows, p.Rows...)

		if p.NextCursor == "" {
			return rows, pages
		}

		require.Less(t, len(pages), 1000, "cursor does not move")

		cursor = p.NextCursor
	}
}

func TestDetail_PagesLoseNothingAndRepeatNothing(t *testing.T) {
	e, _, _ := storyServer(t)
	q := "workspace=ws&from=2026-11-01&to=2026-11-02&dimension=model"
	all := detailOf(t, e, q+"&limit=10000")
	require.Len(t, all.Rows, 10)
	require.Empty(t, all.NextCursor)

	for _, size := range []int{1, 3, 9, 10} {
		rows, pages := detailPages(t, e, q, size)
		assert.Equal(t, all.Rows, rows, "page size %d", size)

		// Only the first page carries the total, and it is the whole query's.
		require.NotNil(t, pages[0].Total)
		assert.Equal(t, all.Total, pages[0].Total)

		for _, p := range pages[1:] {
			assert.Nil(t, p.Total)
		}
	}
}

func TestDetail_LimitIsCapped(t *testing.T) {
	e, pg, _ := storyServer(t)

	w := get(t, e, "/api/v1/billing/cost/detail?from=2026-11-01&to=2026-11-02&limit=999999")
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, float64(client.CostDetailMaxLimit+1), pg.calls[0]["p_limit"])

	for _, bad := range []string{"limit=0", "limit=x", "cursor=nope", "cursor=" + encodeCursor(costLine{Date: "x"})} {
		w := get(t, e, "/api/v1/billing/cost/detail?from=2026-11-01&to=2026-11-02&"+bad)
		assert.Equal(t, http.StatusBadRequest, w.Code, bad)
	}
}

// manyLines is n lines of one day on n endpoints, already in line order.
func manyLines(n int) string {
	var b strings.Builder

	b.WriteString("[")

	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteString(",")
		}

		fmt.Fprintf(&b, `{"date":"2026-11-01","workspace":"ws","endpoint_type":"endpoint","endpoint_name":"ep%06d","model":"m",`+
			`"ledger_rows":1,"total_tokens":%d,"prompt_tokens":0,"completion_tokens":0}`, i, i)
	}

	b.WriteString("]")

	return b.String()
}

func TestExport_StreamsEveryPage(t *testing.T) {
	n := 2*client.CostDetailMaxLimit + 7
	pg := &fakePostgREST{last: "null", rows: map[string]string{"": manyLines(n)}}
	e := newTestServer(t, pg, &fakeStorage{metered: "[]", prices: "[]"})

	w := get(t, e, "/api/v1/billing/cost/export?workspace=ws&from=2026-11-01&to=2026-11-01")
	require.Equal(t, http.StatusOK, w.Code)

	records, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(w.Body.String(), utf8BOM))).ReadAll()
	require.NoError(t, err)
	require.Len(t, records, n+1)

	for i, r := range records[1:] {
		require.Equal(t, fmt.Sprintf("ep%06d", i), r[3])
	}

	// Three pages of the cap, and no total query: the export has no total.
	require.Len(t, pg.calls, 3)

	for _, c := range pg.calls {
		assert.Equal(t, float64(client.CostDetailMaxLimit+1), c["p_limit"])
	}
}

func TestQuery_Refused(t *testing.T) {
	e, pg, _ := storyServer(t)

	for name, q := range map[string]string{
		"no dates":           "",
		"bad date":           "from=2026-11-1&to=2026-11-02",
		"from after to":      "from=2026-11-03&to=2026-11-02",
		"unknown dimension":  "from=2026-11-01&to=2026-11-02&dimension=key",
		"key without dim":    "from=2026-11-01&to=2026-11-02&within_key=x",
		"dim without key":    "from=2026-11-01&to=2026-11-02&within_dim=team",
		"same dimension":     "from=2026-11-01&to=2026-11-02&dimension=team&within_dim=team&within_key=x",
		"bad endpoint type":  "from=2026-11-01&to=2026-11-02&endpoint_type=x",
		"unknown within dim": "from=2026-11-01&to=2026-11-02&within_dim=x&within_key=y",
	} {
		w := get(t, e, "/api/v1/billing/cost?"+q)
		assert.Equal(t, http.StatusBadRequest, w.Code, name)

		var body apiError
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body), name)
		assert.Equal(t, codeBadQuery, body.Code, name)
		assert.NotEmpty(t, body.Hint, name)
	}

	assert.Empty(t, pg.calls)
}

func TestUpstreamErrors(t *testing.T) {
	pg := &fakePostgREST{status: http.StatusBadRequest, body: `{"code":"10357","message":"unknown cost dimension","hint":"h"}`}
	e := newTestServer(t, pg, &fakeStorage{})

	w := get(t, e, "/api/v1/billing/cost?from=2026-11-01&to=2026-11-02")
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.JSONEq(t, pg.body, w.Body.String(), "a client error from the RPC is passed on")

	pg.status, pg.body = http.StatusInternalServerError, "boom"
	w = get(t, e, "/api/v1/billing/cost/export?from=2026-11-01&to=2026-11-02")
	assert.Equal(t, http.StatusBadGateway, w.Code)
	assert.Contains(t, w.Body.String(), codeQueryFailed)
	assert.NotContains(t, w.Body.String(), "boom")
}

func TestEmptyRangeReportsTheLastUsageDate(t *testing.T) {
	pg := &fakePostgREST{last: `"2026-10-20"`}
	e := newTestServer(t, pg, &fakeStorage{})

	for _, path := range []string{"/api/v1/billing/cost", "/api/v1/billing/cost/detail"} {
		w := get(t, e, path+"?workspace=ws&from=2026-11-01&to=2026-11-02")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		var out struct {
			Last  *string           `json:"last_usage_date"`
			Rows  []any             `json:"rows"`
			Total client.CostTotals `json:"total"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		require.NotNil(t, out.Last, path)
		assert.Equal(t, "2026-10-20", *out.Last)
		assert.NotNil(t, out.Rows, path)
		assert.Empty(t, out.Rows, path)
		assert.NotNil(t, out.Total.Amounts, path)
	}

	// With usage in range the date is not looked up.
	e2, pg2, _ := storyServer(t)
	get(t, e2, "/api/v1/billing/cost?workspace=ws&from=2026-11-01&to=2026-11-02")
	assert.Zero(t, pg2.lastHit)
}

// The API-key login reaches PostgREST with the token the auth middleware
// minted, not the key itself.
func TestAPIKeyCallerUsesTheMintedToken(t *testing.T) {
	pg := &fakePostgREST{last: "null"}
	mw := func(c *gin.Context) { c.Set("postgrest_token", "minted") }
	e := newTestServer(t, pg, &fakeStorage{}, mw)

	get(t, e, "/api/v1/billing/cost?from=2026-11-01&to=2026-11-02")
	require.NotEmpty(t, pg.auths)
	assert.Equal(t, "Bearer minted", pg.auths[0])
}

func TestExportMatchesDetail(t *testing.T) {
	e, _, _ := storyServer(t)
	q := "workspace=ws&from=2026-11-01&to=2026-11-02&dimension=model"

	w := get(t, e, "/api/v1/billing/cost/export?"+q)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "text/csv; charset=utf-8", w.Header().Get("Content-Type"))
	assert.Contains(t, w.Header().Get("Content-Disposition"), `filename="cost-ws-2026-11-01-2026-11-02.csv"`)

	body := w.Body.String()
	require.True(t, strings.HasPrefix(body, utf8BOM))

	records, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, utf8BOM))).ReadAll()
	require.NoError(t, err)

	// What a client renders from the detail JSON, as the CLI does.
	detail := detailOf(t, e, q)
	want := [][]string{costcsv.Header}
	for _, r := range detail.Rows {
		want = append(want, costcsv.Row(r))
	}

	assert.Equal(t, want, records)
	assert.Len(t, records, 11)

	var buf bytes.Buffer
	cw, err := newCSV(&buf)
	require.NoError(t, err)
	require.NoError(t, writeRows(cw, nil))
	assert.Equal(t, utf8BOM+strings.Join(costcsv.Header, ",")+"\n", buf.String(), "an empty export still has the header")
}

func TestQuery_ScopePassedToTheRPC(t *testing.T) {
	e, pg, _ := storyServer(t)
	user, sa := "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"

	w := get(t, e, "/api/v1/billing/cost?from=2000-01-01&to=2000-01-02&dimension=breakdown&team=t1&org_unit=rd"+
		"&direct=true&user_id="+user+"&service_account_id="+sa)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Len(t, pg.calls, 1)

	for k, v := range map[string]any{
		"p_team": "t1", "p_org_unit": "rd", "p_direct": true, "p_user_id": user, "p_service_account_id": sa,
		"p_dimension": "breakdown",
	} {
		assert.Equal(t, v, pg.calls[0][k], k)
	}

	var out client.CostSummaryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	assert.Equal(t, "rd", out.OrgUnit)
	assert.True(t, out.Direct)
}

// direct without org_unit is the users under no department.
func TestQuery_DirectWithoutOrgUnitPassedToTheRPC(t *testing.T) {
	e, pg, _ := storyServer(t)

	w := get(t, e, "/api/v1/billing/cost?from=2000-01-01&to=2000-01-02&dimension=breakdown&direct=true")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Len(t, pg.calls, 1)
	assert.Equal(t, true, pg.calls[0]["p_direct"])
	assert.NotContains(t, pg.calls[0], "p_org_unit")

	var out client.CostSummaryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	assert.Empty(t, out.OrgUnit)
	assert.True(t, out.Direct)
}

func TestQuery_ScopeRefused(t *testing.T) {
	e, pg, _ := storyServer(t)

	for name, q := range map[string]string{
		"bad user id":        "user_id=x",
		"bad application id": "service_account_id=x",
		"bad direct":         "org_unit=rd&direct=maybe",
		"bad top":            "top=0",
	} {
		w := get(t, e, "/api/v1/billing/cost?from=2026-11-01&to=2026-11-02&"+q)
		assert.Equal(t, http.StatusBadRequest, w.Code, name)
	}

	assert.Empty(t, pg.calls)
}

func TestSummary_TrendKeepsTheTopKeysPerCurrency(t *testing.T) {
	// Unified 2 CNY on endpoint/qwen, 4 USD on external-endpoint/gpt.
	cny := func(date, key string, tokens int64) map[string]any {
		return row(date, "ws", "endpoint", "ep", "m", key, true, 1, tokens, tokens, 0, 0)
	}
	usd := func(date, key string, tokens int64) map[string]any {
		return row(date, "ws", "external-endpoint", "ext", "m", key, true, 1, tokens, tokens, 0, 0)
	}
	pg := &fakePostgREST{rows: map[string]string{"breakdown": rowsJSON(
		cny("2026-11-01", "a", 3_000_000), cny("2026-11-02", "a", 1_000_000),
		cny("2026-11-01", "b", 2_000_000), cny("2026-11-02", "c", 1_000_000), cny("2026-11-02", "d", 500_000),
		usd("2026-11-02", "d", 1_000_000),
	)}}
	st := &fakeStorage{
		metered: `[{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"ep","model":"m"},
			{"workspace":"ws","endpoint_type":"external-endpoint","endpoint_name":"ext","model":"m"}]`,
		prices: `[{"workspace":"ws","endpoint_type":"endpoint","endpoint_name":"ep","model":"m","version":1,"currency":"CNY",
			"mode":"unified","unified":2,"effective_from":"2026-01-01","enabled":true},
			{"workspace":"ws","endpoint_type":"external-endpoint","endpoint_name":"ext","model":"m","version":1,"currency":"USD",
			"mode":"unified","unified":4,"effective_from":"2026-01-01","enabled":true}]`,
	}
	e := newTestServer(t, pg, st)

	w := get(t, e, "/api/v1/billing/cost?from=2026-11-01&to=2026-11-02&dimension=breakdown&top=2")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var out client.CostSummaryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	require.Len(t, out.Trend, 2)

	assert.Equal(t, client.CostTrend{Currency: "CNY", Series: []client.CostTrendSeries{
		{Key: "a", Label: "a", Amount: "8.00000000", Days: map[string]string{"2026-11-01": "6.00000000", "2026-11-02": "2.00000000"}},
		{Key: "b", Label: "b", Amount: "4.00000000", Days: map[string]string{"2026-11-01": "4.00000000"}},
		{Key: client.CostKeyOther, Amount: "3.00000000", Days: map[string]string{"2026-11-02": "3.00000000"}, OtherKeys: 2},
	}}, out.Trend[0])
	// Each currency ranks its own keys; they are never added together.
	assert.Equal(t, client.CostTrend{Currency: "USD", Series: []client.CostTrendSeries{
		{Key: "d", Label: "d", Amount: "4.00000000", Days: map[string]string{"2026-11-02": "4.00000000"}},
	}}, out.Trend[1])

	// No top, no trend.
	w = get(t, e, "/api/v1/billing/cost?from=2026-11-01&to=2026-11-02&dimension=breakdown")
	assert.NotContains(t, w.Body.String(), `"trend"`)
}
