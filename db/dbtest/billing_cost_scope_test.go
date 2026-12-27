package dbtest

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/lib/pq"
)

// Tests for the scope parameters of api.get_cost_usage and its department,
// breakdown and consumer keys.

// costScope is the scope parameters get_cost_usage and get_usage_by_dimension
// share; nil is no filter.
type costScope struct {
	team, orgUnit, user, sa any
	direct                  bool
}

// scopedTokens sums get_cost_usage per key of dim in scope s as viewer.
func (f *costFixture) scopedTokens(t *testing.T, viewer string, s costScope, dim any) map[string]int64 {
	t.Helper()

	return f.sumByKey(t, viewer, `
		SELECT COALESCE(dim_key, ''), total_tokens
		FROM api.get_cost_usage(p_start_date => '1970-01-01', p_end_date => '2999-12-31', p_dimension => $1,
		    p_endpoint_name => $2, p_team => $3, p_org_unit => $4, p_direct => $5, p_user_id => $6,
		    p_service_account_id => $7)`,
		dim, f.endpoint, s.team, s.orgUnit, s.direct, s.user, s.sa)
}

// usageByAPIKey sums get_usage_by_dimension per API key in scope s as viewer.
func (f *costFixture) usageByAPIKey(t *testing.T, viewer string, s costScope) map[string]int64 {
	t.Helper()

	return f.sumByKey(t, viewer, `
		SELECT api_key_id::text, usage
		FROM api.get_usage_by_dimension(p_start_date => '1970-01-01', p_end_date => '2999-12-31',
		    p_endpoint_name => $1, p_team => $2, p_org_unit => $3, p_direct => $4, p_user_id => $5,
		    p_service_account_id => $6)`,
		f.endpoint, s.team, s.orgUnit, s.direct, s.user, s.sa)
}

func (f *costFixture) sumByKey(t *testing.T, viewer, query string, args ...any) map[string]int64 {
	t.Helper()

	out := map[string]int64{}

	if err := asUser(t, f.db, viewer, nil, func(tx *sql.Tx) error {
		rows, err := tx.Query(query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var k string
			var n int64
			if err := rows.Scan(&k, &n); err != nil {
				return err
			}
			out[k] += n
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("query as %s: %v", viewer, err)
	}

	return out
}

func sumOf(m map[string]int64) (n int64) {
	for _, v := range m {
		n += v
	}

	return n
}

// consumerOf is the consumer key of an API key's usage.
func consumerOf(k costKey) string {
	if k.sa != "" {
		return "app:" + k.sa
	}

	return "user:" + k.user
}

// The scope parameters of get_cost_usage. One fixture serves the subtests:
// the department levels add OrgUnits to it, so they run last.
func TestCostUsage_Scopes(t *testing.T) {
	f := newCostFixture(t)

	t.Run("read the same rows as usage, for every viewer", func(t *testing.T) { testCostScopeMatchesUsage(t, f) })
	t.Run("pages add up to the whole", func(t *testing.T) { testCostScopedPages(t, f) })
	t.Run("the last usage date is the scope's", func(t *testing.T) { testCostScopedLastUsageDate(t, f) })
	t.Run("the users under no department", func(t *testing.T) { testCostUnassigned(t, f) })
	t.Run("departments split one level at a time", func(t *testing.T) { testCostDepartmentLevels(t, f) })
}

// A scoped cost query reads exactly the rows get_usage_by_dimension reads in
// the same scope, for every viewer: the scope parameters never widen what is
// read.
func testCostScopeMatchesUsage(t *testing.T, f *costFixture) {

	scopes := map[string]costScope{
		"all":               {},
		"team T1":           {team: f.names["T1"]},
		"team T2":           {team: f.names["T2"]},
		"unit P":            {orgUnit: f.names["P"]},
		"unit P1":           {orgUnit: f.names["P1"]},
		"unit Q":            {orgUnit: f.names["Q"]},
		"unit P direct":     {orgUnit: f.names["P"], direct: true},
		"no unit":           {direct: true},
		"carol in no unit":  {user: f.users["carol"], direct: true},
		"alice in no unit":  {user: f.users["alice"], direct: true},
		"T2 in no unit":     {team: f.names["T2"], direct: true},
		"alice":             {user: f.users["alice"]},
		"alice in P1":       {user: f.users["alice"], orgUnit: f.names["P1"], direct: true},
		"alice in T2":       {user: f.users["alice"], team: f.names["T2"]},
		"bob":               {user: f.users["bob"]},
		"application":       {sa: f.sa},
		"application in T1": {sa: f.sa, team: f.names["T1"]},
		"unknown unit":      {orgUnit: "cost-no-such-unit"},
		"unknown team":      {team: "cost-no-such-team"},
	}
	visible := map[string]int64{}

	for _, v := range []string{"alice", "bob", "carol", "erin", "outsider", "reader", "tadmin", "dadmin"} {
		for name, s := range scopes {
			want := map[string]int64{}
			for key, n := range f.usageByAPIKey(t, f.users[v], s) {
				want[consumerOf(f.keys[key])] += n
			}

			got := f.scopedTokens(t, f.users[v], s, "consumer")
			if !equalTokens(got, want) {
				t.Errorf("viewer %s, scope %s: cost reads %v, usage %v", v, name, got, want)
			}

			// Every split of a scope but Teams adds up to the scope.
			for _, dim := range []any{nil, "model", "department", "breakdown"} {
				if n := sumOf(f.scopedTokens(t, f.users[v], s, dim)); n != sumOf(want) {
					t.Errorf("viewer %s, scope %s, dimension %v: %d tokens, want %d", v, name, dim, n, sumOf(want))
				}
			}

			visible[v+"/"+name] = sumOf(want)
		}
	}

	// The comparison is not vacuous, and scopes do narrow.
	if visible["reader/all"] <= visible["reader/unit P"] || visible["reader/unit P"] == 0 ||
		visible["dadmin/unit P"] != visible["reader/unit P"] || visible["dadmin/unit Q"] != 0 ||
		visible["outsider/all"] != 0 || visible["alice/bob"] != 0 || visible["tadmin/unit Q"] != 0 ||
		visible["reader/no unit"] == 0 || visible["reader/no unit"] != visible["carol/carol in no unit"] ||
		visible["reader/alice in no unit"] != 0 || visible["dadmin/no unit"] != 0 {
		t.Errorf("visible tokens: %v", visible)
	}
}

// direct without a department is the users' usage under no OrgUnit or under
// a deleted one: the platform breakdown's '_none', split by user, without the
// applications.
func testCostUnassigned(t *testing.T, f *costFixture) {
	reader := f.users["reader"]
	unassigned := costScope{direct: true}

	// frank's usage was recorded under an OrgUnit deleted since.
	f.users["frank-gone"] = rawUser(t, f.db, "cost-frank-gone")
	goneKey := createTestAPIKey(t, f.users["frank-gone"], saWorkspace, 0)
	f.keys[goneKey] = costKey{user: f.users["frank-gone"], dept: "_none"}

	mustExec(t, f.db, `
		INSERT INTO api.group_daily_usage (usage_date, user_id, org_unit_id, workspace,
		    endpoint_type, endpoint_name, model_name, requests, total_tokens, prompt_tokens, completion_tokens, api_key_id)
		VALUES (CURRENT_DATE, $1, -1, $2, 'endpoint', $3, 'm1', 1, 9, 8, 1, $4)`,
		f.users["frank-gone"], saWorkspace, f.endpoint, goneKey)

	got := f.scopedTokens(t, reader, unassigned, "breakdown")
	want := map[string]int64{"user:" + f.users["carol"]: 330, "user:" + f.users["frank-gone"]: 9}

	if !equalTokens(got, want) {
		t.Errorf("breakdown under no department: %v, want %v", got, want)
	}

	if top := f.scopedTokens(t, reader, costScope{}, "breakdown"); top["_none"] != sumOf(want) {
		t.Errorf("platform breakdown counts %d under no department, the scope %d", top["_none"], sumOf(want))
	}

	if got := f.scopedTokens(t, reader, unassigned, "application"); len(got) != 1 || got["_none"] != sumOf(want) {
		t.Errorf("applications under no department: %v", got)
	}

	// Pages count the same rows.
	var paged int64

	if err := asUser(t, f.db, reader, nil, func(tx *sql.Tx) error {
		return tx.QueryRow(`
			SELECT COALESCE(sum(total_tokens), 0)
			FROM api.get_cost_usage('1970-01-01', '2999-12-31', p_endpoint_name => $1, p_limit => 100,
			    p_direct => TRUE)`, f.endpoint).Scan(&paged)
	}); err != nil {
		t.Fatal(err)
	}

	if paged != sumOf(want) {
		t.Errorf("a page under no department has %d tokens, want %d", paged, sumOf(want))
	}

	last := func(viewer string) (d sql.NullString) {
		if err := asUser(t, f.db, f.users[viewer], nil, func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT api.get_cost_last_usage_date(p_direct => TRUE)::text`).Scan(&d)
		}); err != nil {
			t.Fatal(err)
		}

		return d
	}

	if !last("reader").Valid || !last("carol").Valid {
		t.Error("no last usage date under no department for a reader of it")
	}

	if d := last("dadmin"); d.Valid {
		t.Errorf("a department admin reads %s under no department", d.String)
	}
}

func testCostDepartmentLevels(t *testing.T, f *costFixture) {
	reader := f.users["reader"]

	// P2 under P and P11 under P1, with dina directly in P and frank in P11.
	costOrgUnits(t, f.db, f, [2]string{"P2", "P"}, [2]string{"P11", "P1"})

	for _, m := range [][2]string{{"dina", "P"}, {"frank", "P11"}, {"gina", "P2"}} {
		f.users[m[0]] = rawUser(t, f.db, "cost-"+m[0])
		mustExec(t, f.db, `INSERT INTO api.org_unit_members (user_id, org_unit_id, identity_source)
			SELECT $1, $2, (spec).identity_source FROM api.org_units WHERE id = $2`, f.users[m[0]], f.units[m[1]])
		key := createTestAPIKey(t, f.users[m[0]], saWorkspace, 0)
		f.keys[key] = costKey{user: f.users[m[0]]}
		f.record(t, key, "endpoint", "m1", 1000, int64(len(m[0])), nil)
	}
	aggregateUsage(t)

	in := func(unit string) costScope { return costScope{orgUnit: f.names[unit]} }
	total := func(unit string) int64 { return sumOf(f.scopedTokens(t, reader, in(unit), nil)) }
	alice := "user:" + f.users["alice"]

	// The platform splits into the top departments.
	top := f.scopedTokens(t, reader, costScope{}, "breakdown")
	if top["unit:"+f.names["P"]] != total("P") || top["unit:"+f.names["Q"]] != total("Q") ||
		top["_none"] == 0 || top["_app"] == 0 || len(top) != 4 {
		t.Errorf("platform breakdown: %v", top)
	}

	// P splits into its children and its direct users.
	got := f.scopedTokens(t, reader, in("P"), "breakdown")
	want := map[string]int64{
		"unit:" + f.names["P1"]:   total("P1"),
		"unit:" + f.names["P2"]:   total("P2"),
		"user:" + f.users["dina"]: 1004,
	}
	if !equalTokens(got, want) || sumOf(want) != total("P") {
		t.Errorf("P breakdown: %v, want %v adding up to %d", got, want, total("P"))
	}

	departments := f.scopedTokens(t, reader, in("P"), "department")
	if departments[f.names["P1"]] != total("P1") || departments["_direct"] != 1004 || len(departments) != 3 {
		t.Errorf("P departments: %v", departments)
	}

	// One level down: P1 into P11 and alice, recorded under P1 itself.
	got = f.scopedTokens(t, reader, in("P1"), "breakdown")
	if got["unit:"+f.names["P11"]] != total("P11") || got[alice] == 0 || sumOf(got) != total("P1") || len(got) != 2 {
		t.Errorf("P1 breakdown: %v", got)
	}

	// A leaf holds users only.
	got = f.scopedTokens(t, reader, in("P11"), "breakdown")
	if !equalTokens(got, map[string]int64{"user:" + f.users["frank"]: 1005}) {
		t.Errorf("P11 breakdown: %v", got)
	}

	// A Team splits into its members and applications, never into departments.
	got = f.scopedTokens(t, reader, costScope{team: f.names["T1"]}, "breakdown")
	if got[alice] == 0 || got["app:"+f.sa] == 0 || len(got) != 2 {
		t.Errorf("T1 breakdown: %v", got)
	}

	// Labels name departments, members and applications.
	var labels pq.StringArray

	if err := asUser(t, f.db, reader, nil, func(tx *sql.Tx) error {
		return tx.QueryRow(`
			SELECT array_agg(DISTINCT dim_label ORDER BY dim_label)
			FROM api.get_cost_usage('1970-01-01', '2999-12-31', p_dimension => 'breakdown', p_org_unit => $1,
			    p_endpoint_name => $2)`, f.names["P"], f.endpoint).Scan(&labels)
	}); err != nil {
		t.Fatal(err)
	}

	if len(labels) != 3 || !slices.Contains(labels, "Dept P1") || !slices.Contains(labels, "Dept P2") ||
		!slices.ContainsFunc(labels, func(l string) bool { return strings.HasPrefix(l, "cost-dina") }) {
		t.Errorf("P breakdown labels: %q", labels)
	}
}

// Pages of a scoped query add up to the whole, however few of the ledger rows
// are in scope.
func testCostScopedPages(t *testing.T, f *costFixture) {
	reader := f.users["reader"]

	page := func(limit any, after any) (out [][]string) {
		if err := asUser(t, f.db, reader, nil, func(tx *sql.Tx) error {
			rows, err := tx.Query(`
				SELECT date::text, workspace, endpoint_type, endpoint_name, model, COALESCE(dim_key, ''), total_tokens::text
				FROM api.get_cost_usage('1970-01-01', '2999-12-31', p_dimension => 'consumer', p_endpoint_name => $1,
				    p_limit => $2, p_after => $3, p_team => $4)`, f.endpoint, limit, after, f.names["T2"])
			if err != nil {
				return err
			}
			defer rows.Close()

			for rows.Next() {
				r := make([]string, 7)
				if err := rows.Scan(&r[0], &r[1], &r[2], &r[3], &r[4], &r[5], &r[6]); err != nil {
					return err
				}
				out = append(out, r)
			}

			return rows.Err()
		}); err != nil {
			t.Fatal(err)
		}

		return out
	}

	all := page(nil, nil)
	if len(all) < 3 {
		t.Fatalf("T2 has %d lines", len(all))
	}

	var paged [][]string

	var after any

	for n := 0; n < 50; n++ {
		p := page(1, after)
		if len(p) == 0 {
			break
		}

		paged = append(paged, p...)
		after = pq.Array(p[len(p)-1][:6])
	}

	if !equalLines(paged, all) {
		t.Errorf("paged %v, whole %v", paged, all)
	}
}

// The empty state's last usage date is the scope's.
func testCostScopedLastUsageDate(t *testing.T, f *costFixture) {

	last := func(viewer, orgUnit string) (d sql.NullString) {
		if err := asUser(t, f.db, f.users[viewer], nil, func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT api.get_cost_last_usage_date(p_org_unit => $1)::text`, orgUnit).Scan(&d)
		}); err != nil {
			t.Fatal(err)
		}

		return d
	}

	if !last("reader", f.names["Q"]).Valid || !last("dadmin", f.names["P"]).Valid {
		t.Error("no last usage date in a readable scope")
	}

	if d := last("dadmin", f.names["Q"]); d.Valid {
		t.Errorf("a department admin reads %s in a department they do not manage", d.String)
	}
}
