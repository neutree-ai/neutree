package dbtest

import (
	"encoding/csv"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/neutree-ai/neutree/internal/middleware"
	"github.com/neutree-ai/neutree/internal/routes/billing"
	"github.com/neutree-ai/neutree/pkg/client"
	"github.com/neutree-ai/neutree/pkg/costcsv"
)

// The cost routes against PostgREST and the billing tables: the RPC as the
// caller, prices read as the service, pkg/billing in between.

// priceCostFixture meters and prices the fixture's targets, from ten days ago:
//
//	default/endpoint/m1           split 4 / 12, cache 1 (CNY)
//	default/endpoint/m2           metered, no price
//	default/external-endpoint/m2  unified 2 (USD)
//	wsB/external-endpoint/m1      switched off, with a price from before
func priceCostFixture(t *testing.T, f *costFixture) {
	t.Helper()

	for _, m := range [][3]string{
		{saWorkspace, "endpoint", "m1"}, {saWorkspace, "endpoint", "m2"}, {saWorkspace, "external-endpoint", "m2"},
	} {
		mustExec(t, f.db, `INSERT INTO api.billing_metered_targets (workspace, endpoint_type, endpoint_name, model, enabled)
			VALUES ($1, $2, $3, $4, TRUE)`, m[0], m[1], f.endpoint, m[2])
	}

	mustExec(t, f.db, `INSERT INTO api.billing_price_versions
		(workspace, endpoint_type, endpoint_name, model, version, currency, mode, input, output, cache_read, effective_from)
		VALUES ($1, 'endpoint', $2, 'm1', 1, 'CNY', 'split', 4, 12, 1, api.billing_today() - 10)`, saWorkspace, f.endpoint)
	mustExec(t, f.db, `INSERT INTO api.billing_price_versions
		(workspace, endpoint_type, endpoint_name, model, version, currency, mode, unified, effective_from)
		VALUES ($1, 'external-endpoint', $2, 'm2', 1, 'USD', 'unified', 2, api.billing_today() - 10)`, saWorkspace, f.endpoint)

	mustExec(t, f.db, `INSERT INTO api.billing_metered_targets (workspace, endpoint_type, endpoint_name, model, enabled)
		VALUES ($1, 'external-endpoint', $2, 'm1', FALSE)`, f.wsB, f.endpoint)
	mustExec(t, f.db, `INSERT INTO api.billing_price_versions
		(workspace, endpoint_type, endpoint_name, model, version, currency, mode, unified, effective_from)
		VALUES ($1, 'external-endpoint', $2, 'm1', 1, 'CNY', 'unified', 1, api.billing_today() - 10)`, f.wsB, f.endpoint)

	t.Cleanup(func() {
		purgeBilling(f.db, `endpoint_name = $1`, f.endpoint)
	})
}

func costServer(t *testing.T) *httptest.Server {
	t.Helper()
	gin.SetMode(gin.TestMode)

	e := gin.New()
	billing.RegisterBillingRoutes(e.Group("/api/v1"), nil, &billing.Dependencies{
		Storage: NewTestStorage(t), StorageAccessURL: GetPostgRESTURL(),
	})

	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)

	return srv
}

func tokenOf(t *testing.T, userID string) string {
	t.Helper()

	tok, err := middleware.GeneratePostgrestToken(userID, nil, TestJWTSecret)
	if err != nil {
		t.Fatal(err)
	}

	return tok
}

func TestCostRoutes_EndToEnd(t *testing.T) {
	f := newCostFixture(t)
	priceCostFixture(t, f)
	srv := costServer(t)

	var today string
	if err := f.db.QueryRow(`SELECT api.billing_today()::text`).Scan(&today); err != nil {
		t.Fatal(err)
	}

	detailAs := func(t *testing.T, user string, q client.CostQuery) *client.CostDetailResponse {
		t.Helper()

		q.From, q.To, q.EndpointName = today, today, f.endpoint
		out, err := client.NewClient(srv.URL, client.WithAPIKey("Bearer "+tokenOf(t, f.users[user]))).Cost.Detail(q)
		if err != nil {
			t.Fatalf("detail as %s: %v", user, err)
		}

		return out
	}

	t.Run("prices the readable usage of every workspace", func(t *testing.T) {
		out := detailAs(t, "reader", client.CostQuery{})
		tot := out.Total

		// m1: alice (60*4 + 40*1 + 10*12) + bob (200*4 + 20*12) + erin degraded (11*4 + 1*12), per million.
		if tot.Amounts["CNY"] != "0.00149600" || tot.Amounts["USD"] != "0.00088000" || len(tot.Amounts) != 2 {
			t.Errorf("amounts %v", tot.Amounts)
		}

		if tot.UnpricedTokens != 340 || tot.NotMeteredTokens != 55 || tot.DegradedRows != 1 || tot.Tokens != 1177 {
			t.Errorf("totals %+v", tot)
		}
	})

	t.Run("an owner sees their own keys across workspaces", func(t *testing.T) {
		out := detailAs(t, "alice", client.CostQuery{})
		if out.Total.Amounts["CNY"] != "0.00040000" || out.Total.UnpricedTokens != 10 || out.Total.NotMeteredTokens != 55 || len(out.Rows) != 3 {
			t.Errorf("alice: %+v", out)
		}

		ws := detailAs(t, "alice", client.CostQuery{Workspace: f.wsB})
		if len(ws.Rows) != 1 || ws.Rows[0].Status != client.CostStatusNotMetered {
			t.Errorf("alice in wsB: %+v", ws.Rows)
		}
	})

	t.Run("nothing readable: empty, and no last usage date", func(t *testing.T) {
		out := detailAs(t, "outsider", client.CostQuery{})
		if len(out.Rows) != 0 || out.Total.LedgerRows != 0 || out.LastUsageDate != nil {
			t.Errorf("outsider: %+v", out)
		}
	})

	t.Run("a range with no usage gives the last usage date", func(t *testing.T) {
		out, err := client.NewClient(srv.URL, client.WithAPIKey("Bearer "+tokenOf(t, f.users["alice"]))).Cost.Detail(
			client.CostQuery{From: "2000-01-01", To: "2000-01-31", Workspace: f.wsB})
		if err != nil || out.LastUsageDate == nil || *out.LastUsageDate != today {
			t.Errorf("empty range: %+v, %v; want last usage %s", out, err, today)
		}
	})

	t.Run("a department drill-down by member", func(t *testing.T) {
		out := detailAs(t, "reader", client.CostQuery{Dimension: "user", WithinDim: "department", WithinKey: f.names["Q"]})

		got := map[string]string{}
		for _, r := range out.Rows {
			got[r.DimKey] = r.Amount
		}

		if len(got) != 2 || got[f.users["bob"]] != "0.00104000" || got[f.users["erin"]] != "0.00005600" {
			t.Errorf("department Q by user: %v", got)
		}
	})

	t.Run("pages of the detail add up to the whole", func(t *testing.T) {
		all := detailAs(t, "reader", client.CostQuery{Dimension: "team"})

		var rows []client.CostDetailRow

		q := client.CostQuery{Dimension: "team", Limit: 2}
		for n := 0; n < 50; n++ {
			page := detailAs(t, "reader", q)
			if n > 0 && page.Total != nil {
				t.Errorf("page %d has a total", n)
			}

			rows = append(rows, page.Rows...)
			if page.NextCursor == "" {
				break
			}

			q.Cursor = page.NextCursor
		}

		if len(rows) != len(all.Rows) || len(rows) < 3 {
			t.Fatalf("pages gave %d rows, one fetch %d", len(rows), len(all.Rows))
		}

		for i := range rows {
			if strings.Join(costcsv.Row(rows[i]), ",") != strings.Join(costcsv.Row(all.Rows[i]), ",") {
				t.Errorf("row %d: paged %v, whole %v", i, rows[i], all.Rows[i])
			}
		}
	})

	t.Run("the CSV export is the detail in the shared layout", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/billing/cost/export?"+client.CostQuery{
			From: today, To: today, EndpointName: f.endpoint, Dimension: "team",
		}.Values().Encode(), nil)
		req.Header.Set("Authorization", "Bearer "+tokenOf(t, f.users["reader"]))

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("export: %d %s", resp.StatusCode, body)
		}

		records, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(string(body), "\xEF\xBB\xBF"))).ReadAll()
		if err != nil {
			t.Fatal(err)
		}

		want := [][]string{costcsv.Header}
		for _, r := range detailAs(t, "reader", client.CostQuery{Dimension: "team"}).Rows {
			want = append(want, costcsv.Row(r))
		}

		if len(records) != len(want) || len(want) < 2 {
			t.Fatalf("export has %d records, detail %d", len(records), len(want))
		}

		for i := range want {
			if strings.Join(records[i], ",") != strings.Join(want[i], ",") {
				t.Errorf("record %d: export %v, detail %v", i, records[i], want[i])
			}
		}
	})
}
