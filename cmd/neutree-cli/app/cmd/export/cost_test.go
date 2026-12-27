package export

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/pkg/client"
	"github.com/neutree-ai/neutree/pkg/costcsv"
)

type fakeCostDetailer struct {
	resp *client.CostDetailResponse
	err  error
	got  client.CostQuery
}

func (f *fakeCostDetailer) Detail(q client.CostQuery) (*client.CostDetailResponse, error) {
	f.got = q
	return f.resp, f.err
}

func costResponse() *client.CostDetailResponse {
	return &client.CostDetailResponse{
		Total: &client.CostTotals{LedgerRows: 3, Tokens: 30, PricedTokens: 10, UnpricedTokens: 12, NotMeteredTokens: 8, DegradedRows: 1},
		Rows: []client.CostDetailRow{
			{Date: "2026-07-15", Workspace: "default", EndpointType: "endpoint", EndpointName: "ep", Model: "m1",
				DimKey: "_none", Status: client.CostStatusPriced, LedgerRows: 1, DegradedRows: 1, TotalTokens: 10,
				InputTokens: 6, CacheTokens: 0, OutputTokens: 4,
				Price:       &client.CostPrice{Version: 3, Mode: "split", Currency: "CNY", Input: "4", Output: "12", CacheRead: "1", EffectiveFrom: "2026-07-01"},
				InputAmount: "0.00002400", CacheAmount: "0.00000000", OutputAmount: "0.00004800", Amount: "0.00007200"},
			{Date: "2026-07-15", Workspace: "default", EndpointType: "endpoint", EndpointName: "ep", Model: "m2",
				Status: client.CostStatusUnpriced, LedgerRows: 1, TotalTokens: 12, InputTokens: 12},
			{Date: "2026-07-15", Workspace: "default", EndpointType: "endpoint", EndpointName: "ep", Model: "m3",
				Status: client.CostStatusNotMetered, LedgerRows: 1, TotalTokens: 8, InputTokens: 8},
		},
	}
}

func runCost(t *testing.T, src costDetailer, opts *costOptions) (int, string, string, error) {
	t.Helper()

	var out, errOut bytes.Buffer
	n, err := runCostExport(src, &out, &errOut, fixedNow, opts)

	return n, out.String(), errOut.String(), err
}

func TestCostExport_CSVIsTheSharedLayout(t *testing.T) {
	src := &fakeCostDetailer{resp: costResponse()}

	n, out, _, err := runCost(t, src, &costOptions{workspace: "default", format: "csv"})
	require.NoError(t, err)
	assert.Equal(t, 3, n)

	records, err := csv.NewReader(strings.NewReader(out)).ReadAll()
	require.NoError(t, err)

	want := [][]string{costcsv.Header}
	for _, r := range src.resp.Rows {
		want = append(want, costcsv.Row(r))
	}

	assert.Equal(t, want, records)
	assert.Equal(t, "CNY", records[1][16])
	assert.Equal(t, "0.00007200", records[1][len(records[1])-1])
}

func TestCostExport_JSONFormats(t *testing.T) {
	for _, format := range []string{"json", "jsonl"} {
		src := &fakeCostDetailer{resp: costResponse()}
		_, out, _, err := runCost(t, src, &costOptions{workspace: "default", format: format})
		require.NoError(t, err)

		var rows []client.CostDetailRow
		if format == "json" {
			require.NoError(t, json.Unmarshal([]byte(out), &rows))
		} else {
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				var r client.CostDetailRow
				require.NoError(t, json.Unmarshal([]byte(line), &r))
				rows = append(rows, r)
			}
		}

		assert.Equal(t, src.resp.Rows, rows, format)
	}
}

func TestCostExport_Query(t *testing.T) {
	src := &fakeCostDetailer{resp: &client.CostDetailResponse{}}

	_, _, _, err := runCost(t, src, &costOptions{
		workspace: "default", allWorkspaces: true, format: "csv",
		until: "2026-07-10", dimension: "user", withinDim: "department", withinKey: "_app",
		endpoint: "ep", endpointType: "endpoint", model: "m1",
	})
	require.NoError(t, err)
	assert.Equal(t, client.CostQuery{
		Workspace: "", From: "2026-06-11", To: "2026-07-10",
		Dimension: "user", WithinDim: "department", WithinKey: "_app",
		EndpointType: "endpoint", EndpointName: "ep", Model: "m1", Limit: client.CostDetailMaxLimit,
	}, src.got, "-A reads every workspace; the window matches model-usage")

	_, _, _, err = runCost(t, src, &costOptions{workspace: "team-ws", format: "csv"})
	require.NoError(t, err)
	assert.Equal(t, "team-ws", src.got.Workspace)
	assert.Equal(t, "2026-06-17", src.got.From)
	assert.Equal(t, "2026-07-16", src.got.To)
}

func TestCostExport_Warnings(t *testing.T) {
	_, _, stderr, err := runCost(t, &fakeCostDetailer{resp: costResponse()}, &costOptions{format: "csv"})
	require.NoError(t, err)
	assert.Equal(t, "warning: 12 token(s) unpriced, with no cost; 8 token(s) with billing off, so no cost is counted; "+
		"1 ledger row(s) priced without the cache price (cache hits missing or invalid)\n", stderr)

	clean := costResponse()
	clean.Total = &client.CostTotals{LedgerRows: 1, Tokens: 10, PricedTokens: 10}
	_, _, stderr, err = runCost(t, &fakeCostDetailer{resp: clean}, &costOptions{format: "csv"})
	require.NoError(t, err)
	assert.Empty(t, stderr)

	last := "2026-06-30"
	empty := &client.CostDetailResponse{CostScope: client.CostScope{From: "2026-07-01", To: "2026-07-16"}, LastUsageDate: &last, Total: &client.CostTotals{}}
	n, out, stderr, err := runCost(t, &fakeCostDetailer{resp: empty}, &costOptions{format: "csv"})
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, strings.Join(costcsv.Header, ",")+"\n", out)
	assert.Equal(t, "note: no usage from 2026-07-01 to 2026-07-16; the last usage is on 2026-06-30\n", stderr)
}

func TestCostExport_Failures(t *testing.T) {
	src := &fakeCostDetailer{err: errors.New("server returned status 403")}
	_, out, _, err := runCost(t, src, &costOptions{format: "csv"})
	require.Error(t, err)
	assert.Empty(t, out, "no header before the data")

	_, _, _, err = runCost(t, &fakeCostDetailer{resp: costResponse()}, &costOptions{format: "xml"})
	require.ErrorContains(t, err, "unsupported format")

	_, _, _, err = runCost(t, &fakeCostDetailer{resp: costResponse()}, &costOptions{format: "csv", since: "2026-07-20", until: "2026-07-10"})
	require.ErrorContains(t, err, "after")
}

// pagedDetailer serves rows in pages of the asked size, as the server does.
type pagedDetailer struct {
	rows  []client.CostDetailRow
	total *client.CostTotals
	calls []client.CostQuery
}

func (p *pagedDetailer) Detail(q client.CostQuery) (*client.CostDetailResponse, error) {
	p.calls = append(p.calls, q)

	start := 0
	if q.Cursor != "" {
		start, _ = strconv.Atoi(q.Cursor)
	}

	end := min(start+q.Limit, len(p.rows))
	resp := &client.CostDetailResponse{Rows: p.rows[start:end]}

	if end < len(p.rows) {
		resp.NextCursor = strconv.Itoa(end)
	}

	if q.Cursor == "" {
		resp.Total = p.total
	}

	return resp, nil
}

func TestCostExport_PagesEqualOneFetch(t *testing.T) {
	var rows []client.CostDetailRow
	for i := 0; i < 23; i++ {
		r := costResponse().Rows[i%3]
		r.Date = fmt.Sprintf("2026-07-%02d", 1+i)
		rows = append(rows, r)
	}

	for _, format := range []string{"csv", "json", "jsonl"} {
		one := &pagedDetailer{rows: rows, total: costResponse().Total}
		_, want, wantErr, err := runCost(t, one, &costOptions{format: format, pageSize: 100})
		require.NoError(t, err)
		require.Len(t, one.calls, 1)

		paged := &pagedDetailer{rows: rows, total: costResponse().Total}
		n, got, gotErr, err := runCost(t, paged, &costOptions{format: format, pageSize: 5})
		require.NoError(t, err)
		assert.Equal(t, 23, n)
		assert.Len(t, paged.calls, 5)
		assert.Equal(t, want, got, format)
		assert.Equal(t, wantErr, gotErr, "the warning comes once, from the first page's total")
	}

	// Without a page size the CLI asks for the server's cap.
	d := &pagedDetailer{rows: rows}
	_, _, _, err := runCost(t, d, &costOptions{format: "csv"})
	require.NoError(t, err)
	assert.Equal(t, client.CostDetailMaxLimit, d.calls[0].Limit)
}

func TestCostCmd_Flags(t *testing.T) {
	for name, args := range map[string][]string{
		"workspace and -A":     {"-w", "x", "-A"},
		"within-dim alone":     {"--within-dim", "team"},
		"within-key alone":     {"--within-key", "x"},
		"positional arguments": {"extra"},
	} {
		cmd := newCostCmd()
		cmd.SetArgs(args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		assert.Error(t, cmd.Execute(), name)
	}
}
