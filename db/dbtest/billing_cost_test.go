package dbtest

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/lib/pq"
)

// Tests for api.get_cost_usage: the usage the cost pages price is the usage
// get_usage_by_dimension lets the caller read, key by key of every dimension.

// costFixture is usage on one endpoint of its own, so other tests' rows in
// the shared "default" workspace never mix in.
type costFixture struct {
	db       *sql.DB
	endpoint string
	wsB      string
	units    map[string]int    // short name -> id
	names    map[string]string // short name -> OrgUnit or Team name
	teams    map[string]int
	users    map[string]string
	keys     map[string]costKey // key id -> owner attributes
	sa       string
}

// costKey is what the ledger records for a key's rows.
type costKey struct {
	user, sa, dept string
	teams          []string
}

func costOrgUnits(t *testing.T, db *sql.DB, f *costFixture, units ...[2]string) {
	t.Helper()

	source := newOrgName("cost-src")

	// Units added under an earlier one join its tree, so its source.
	if parent := units[0][1]; f.units[parent] != 0 {
		if err := db.QueryRow(`SELECT (spec).identity_source FROM api.org_units WHERE id = $1`,
			f.units[parent]).Scan(&source); err != nil {
			t.Fatal(err)
		}
	} else {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		mustTxExec(t, tx, `SET LOCAL session_replication_role = replica`)
		mustTxExec(t, tx, `
			INSERT INTO api.identity_sources (api_version, kind, metadata)
			VALUES ('v1', 'IdentitySource', ROW($1, NULL, NULL, NULL, now(), now(), NULL, NULL)::api.metadata)`, source)
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}

	for _, u := range units {
		short, parent := u[0], u[1]
		name := newOrgName("cost-" + strings.ToLower(short))
		parentName := ""
		if parent != "" {
			parentName = f.names[parent]
		}

		var id int
		if err := db.QueryRow(`
			INSERT INTO api.org_units (api_version, kind, metadata, spec, path)
			VALUES ('v1', 'OrgUnit', ROW($1, $4, NULL, NULL, NULL, NULL, NULL, NULL)::api.metadata,
			        ROW($2, $3, $5)::api.org_unit_spec, '/0/')
			RETURNING id`, name, source, "ext-"+name, "Dept "+short, parentName).Scan(&id); err != nil {
			t.Fatalf("creating OrgUnit %s failed: %v", short, err)
		}

		f.units[short], f.names[short] = id, name
	}

	t.Cleanup(func() {
		for i := len(units) - 1; i >= 0; i-- {
			_, _ = db.Exec(`DELETE FROM api.org_unit_members WHERE org_unit_id = $1`, f.units[units[i][0]])
			_, _ = db.Exec(`DELETE FROM api.org_units WHERE id = $1`, f.units[units[i][0]])
		}
		_, _ = db.Exec(`DELETE FROM api.identity_sources WHERE (metadata).name = $1`, source)
	})
}

// recordCostUsage records one request on the fixture's endpoint.
func (f *costFixture) record(t *testing.T, key, endpointType, model string, prompt, completion int64, cacheRead any) {
	t.Helper()

	mustExec(t, f.db, `
		SELECT api.record_api_usage(
			p_api_key_id := $1, p_request_id := $2, p_usage_amount := $3,
			p_endpoint_name := $4, p_endpoint_type := $5, p_model_name := $6,
			p_prompt_tokens := $7, p_completion_tokens := $8, p_cache_read_tokens := $9)`,
		key, newOrgName("cost-req"), prompt+completion, f.endpoint, endpointType, model, prompt, completion, cacheRead)
}

// newCostFixture builds two top departments P (with P1 under it) and Q,
// Teams T1 and T2, and usage of:
//
//	alice  P1, T1 + T2   keys in default and wsB
//	bob    Q, T2         key in default
//	carol  none          key in default
//	erin   Q             key in default, deleted after use
//	sa     of T1         key in default
func newCostFixture(t *testing.T) *costFixture {
	t.Helper()

	db := GetTestDB(t)
	f := &costFixture{
		db: db, endpoint: newOrgName("cost-ep"), wsB: newOrgName("cost-ws"),
		units: map[string]int{}, names: map[string]string{}, teams: map[string]int{},
		users: map[string]string{}, keys: map[string]costKey{},
	}

	costOrgUnits(t, db, f, [2]string{"P", ""}, [2]string{"P1", "P"}, [2]string{"Q", ""})

	for _, short := range []string{"T1", "T2"} {
		f.names[short] = newOrgName("cost-" + strings.ToLower(short))
		f.teams[short] = manualTeam(t, db, f.names[short])
	}

	for _, u := range []string{"alice", "bob", "carol", "erin", "outsider", "reader", "tadmin", "dadmin"} {
		f.users[u] = rawUser(t, db, "cost-"+u)
	}

	member := func(user, unit string, teams ...string) {
		if unit != "" {
			mustExec(t, db, `INSERT INTO api.org_unit_members (user_id, org_unit_id, identity_source)
				SELECT $1, $2, (spec).identity_source FROM api.org_units WHERE id = $2`, f.users[user], f.units[unit])
		}

		for _, team := range teams {
			mustExec(t, db, `INSERT INTO api.team_members (team_id, user_id) VALUES ($1, $2)`, f.teams[team], f.users[user])
		}
	}
	member("alice", "P1", "T1", "T2")
	member("bob", "Q", "T2")
	member("erin", "Q")

	bindGlobal(t, db, f.users["reader"], customRole(t, db, "workspace:usage-read"))
	bindTeam(t, db, f.users["tadmin"], "team-admin", f.names["T1"])
	seedRoleAssignment(t, db, roleAssignment{
		UserID: f.users["dadmin"], Role: customRole(t, db, "org_unit:usage-read"), OrgUnit: f.names["P"], SubjectKind: "User",
	})

	sa, err := createSA(t, db, f.users["tadmin"], f.teams["T1"])
	if err != nil {
		t.Fatalf("creating a ServiceAccount failed: %v", err)
	}
	f.sa = sa

	aliceKey := createTestAPIKey(t, f.users["alice"], saWorkspace, 0)
	aliceKeyB := createTestAPIKey(t, f.users["alice"], f.wsB, 0)
	bobKey := createTestAPIKey(t, f.users["bob"], saWorkspace, 0)
	carolKey := createTestAPIKey(t, f.users["carol"], saWorkspace, 0)
	erinKey := createTestAPIKey(t, f.users["erin"], saWorkspace, 0)
	saKey, err := createSAKey(t, db, f.users["tadmin"], sa, saWorkspace, nil)
	if err != nil {
		t.Fatalf("creating an SA key failed: %v", err)
	}

	alice := costKey{user: f.users["alice"], dept: f.names["P"], teams: []string{f.names["T1"], f.names["T2"]}}
	f.keys[aliceKey], f.keys[aliceKeyB] = alice, alice
	f.keys[bobKey] = costKey{user: f.users["bob"], dept: f.names["Q"], teams: []string{f.names["T2"]}}
	f.keys[carolKey] = costKey{user: f.users["carol"], dept: "_none"}
	f.keys[erinKey] = costKey{user: f.users["erin"], dept: f.names["Q"]}
	f.keys[saKey] = costKey{sa: sa, dept: "_app", teams: []string{f.names["T1"]}}

	f.record(t, aliceKey, "endpoint", "m1", 100, 10, 40)
	f.record(t, aliceKey, "endpoint", "m2", 7, 3, nil)
	f.record(t, aliceKeyB, "external-endpoint", "m1", 50, 5, 60) // cache above prompt
	f.record(t, bobKey, "endpoint", "m1", 200, 20, 0)
	f.record(t, carolKey, "endpoint", "m2", 300, 30, nil)
	f.record(t, erinKey, "endpoint", "m1", 11, 1, nil)
	f.record(t, saKey, "external-endpoint", "m2", 400, 40, 100)
	aggregateUsage(t)

	mustExec(t, db, `DELETE FROM api.api_keys WHERE id = $1`, erinKey)

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.group_daily_usage WHERE endpoint_name = $1`, f.endpoint)
		_, _ = db.Exec(`DELETE FROM api.api_daily_usage WHERE (spec).api_key_id::text = ANY ($1)`, keyList(f.keys))
	})

	return f
}

func keyList(keys map[string]costKey) string {
	ids := make([]string, 0, len(keys))
	for id := range keys {
		ids = append(ids, id)
	}

	return "{" + strings.Join(ids, ",") + "}"
}

type usageKeyRow struct {
	key, date, endpointType, model string
	tokens                         int64
}

// usageRows reads get_usage_by_dimension on the fixture's endpoint as viewer.
func (f *costFixture) usageRows(t *testing.T, viewer string, ws, team, orgUnit any) []usageKeyRow {
	t.Helper()

	var out []usageKeyRow

	if err := asUser(t, f.db, viewer, nil, func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT api_key_id::text, date::text, COALESCE(endpoint_type, ''), COALESCE(model_name, ''), usage
			FROM api.get_usage_by_dimension(p_start_date => '1970-01-01', p_end_date => '2999-12-31',
			    p_endpoint_name => $1, p_workspace => $2, p_team => $3, p_org_unit => $4)`,
			f.endpoint, ws, team, orgUnit)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var r usageKeyRow
			if err := rows.Scan(&r.key, &r.date, &r.endpointType, &r.model, &r.tokens); err != nil {
				return err
			}
			out = append(out, r)
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("get_usage_by_dimension as %s: %v", viewer, err)
	}

	return out
}

// costTokens sums get_cost_usage per key of dim as viewer.
func (f *costFixture) costTokens(t *testing.T, viewer string, ws any, dim, withinDim, withinKey any) map[string]int64 {
	t.Helper()

	out := map[string]int64{}

	if err := asUser(t, f.db, viewer, nil, func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT COALESCE(dim_key, ''), total_tokens
			FROM api.get_cost_usage(p_start_date => '1970-01-01', p_end_date => '2999-12-31',
			    p_workspace => $1, p_dimension => $2, p_within_dim => $3, p_within_key => $4,
			    p_endpoint_name => $5)`,
			ws, dim, withinDim, withinKey, f.endpoint)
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
		t.Fatalf("get_cost_usage as %s: %v", viewer, err)
	}

	return out
}

// expected sums usage rows per key of dim, from what the ledger records for
// each API key.
func (f *costFixture) expected(t *testing.T, rows []usageKeyRow, dim string) map[string]int64 {
	t.Helper()

	out := map[string]int64{}

	for _, r := range rows {
		k, ok := f.keys[r.key]
		if !ok {
			t.Fatalf("usage of a key outside the fixture: %+v", r)
		}

		var keys []string

		switch dim {
		case "":
			keys = []string{""}
		case "model":
			keys = []string{r.model}
		case "endpoint":
			keys = []string{r.endpointType + "/" + f.endpoint}
		case "date":
			keys = []string{r.date}
		case "user":
			keys = []string{orNone(k.user)}
		case "application":
			keys = []string{orNone(k.sa)}
		case "department":
			keys = []string{k.dept}
		case "team":
			keys = k.teams
			if len(keys) == 0 {
				keys = []string{"_none"}
			}
		}

		for _, key := range keys {
			out[key] += r.tokens
		}
	}

	return out
}

func orNone(s string) string {
	if s == "" {
		return "_none"
	}

	return s
}

func TestCostUsage_ScopeMatchesUsage(t *testing.T) {
	f := newCostFixture(t)
	dims := []string{"", "model", "endpoint", "date", "user", "application", "team", "department"}

	viewers := []string{"alice", "bob", "carol", "erin", "outsider", "reader", "tadmin", "dadmin"}
	visible := map[string]int{}

	for _, v := range viewers {
		for _, ws := range []any{nil, saWorkspace, f.wsB} {
			rows := f.usageRows(t, f.users[v], ws, nil, nil)
			if ws == nil {
				visible[v] = len(rows)
			}

			for _, dim := range dims {
				var d any
				if dim != "" {
					d = dim
				}

				want := f.expected(t, rows, dim)
				if got := f.costTokens(t, f.users[v], ws, d, nil, nil); !equalTokens(got, want) {
					t.Errorf("%s, workspace %v, dimension %q: cost %v, usage %v", v, ws, dim, got, want)
				}
			}
		}
	}

	// The fixture is only a check if the viewers see different slices.
	for v, want := range map[string]int{"alice": 3, "erin": 1, "outsider": 0, "reader": 7, "tadmin": 4, "dadmin": 3} {
		if visible[v] != want {
			t.Errorf("%s sees %d usage rows, want %d", v, visible[v], want)
		}
	}

	t.Run("a drill-down into a Team or department reads what p_team or p_org_unit reads", func(t *testing.T) {
		for _, v := range viewers {
			for _, tc := range []struct{ dim, short string }{{"team", "T1"}, {"team", "T2"}, {"department", "P"}, {"department", "Q"}} {
				var team, unit any
				if tc.dim == "team" {
					team = f.names[tc.short]
				} else {
					unit = f.names[tc.short]
				}

				want := f.expected(t, f.usageRows(t, f.users[v], nil, team, unit), "model")
				if got := f.costTokens(t, f.users[v], nil, "model", tc.dim, f.names[tc.short]); !equalTokens(got, want) {
					t.Errorf("%s within %s %s: cost %v, usage %v", v, tc.dim, tc.short, got, want)
				}
			}
		}
	})

	t.Run("departments add up to the total; Teams count a row once per Team", func(t *testing.T) {
		reader := f.users["reader"]
		total := f.costTokens(t, reader, nil, nil, nil, nil)[""]

		var depts int64
		for _, n := range f.costTokens(t, reader, nil, "department", nil, nil) {
			depts += n
		}

		if depts != total || total != 1177 {
			t.Errorf("departments %d, total %d; want both 1177", depts, total)
		}

		got := f.costTokens(t, reader, nil, "department", nil, nil)
		if got["_app"] != 440 || got["_none"] != 330 || got[f.names["P"]] != 175 || got[f.names["Q"]] != 232 {
			t.Errorf("departments: %v", got)
		}

		teams := f.costTokens(t, reader, nil, "team", nil, nil)
		if teams[f.names["T1"]] != 615 || teams[f.names["T2"]] != 395 || teams["_none"] != 342 {
			t.Errorf("teams: %v", teams)
		}
	})
}

func equalTokens(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}

	for k, v := range a {
		if b[k] != v {
			return false
		}
	}

	return true
}

type costUsageRow struct {
	key, label                sql.NullString
	model                     string
	ledgerRows, total, prompt int64
	cacheRead                 sql.NullInt64
	badRows, badPrompt        int64
}

func (f *costFixture) costRows(t *testing.T, viewer string, dim any) []costUsageRow {
	t.Helper()

	var out []costUsageRow

	if err := asUser(t, f.db, viewer, nil, func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT dim_key, dim_label, model, ledger_rows, total_tokens, prompt_tokens, cache_read_tokens,
			       bad_cache_rows, bad_cache_prompt_tokens
			FROM api.get_cost_usage('1970-01-01', '2999-12-31', p_dimension => $1, p_endpoint_name => $2)`,
			dim, f.endpoint)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var r costUsageRow
			if err := rows.Scan(&r.key, &r.label, &r.model, &r.ledgerRows, &r.total, &r.prompt, &r.cacheRead, &r.badRows, &r.badPrompt); err != nil {
				return err
			}
			out = append(out, r)
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("get_cost_usage: %v", err)
	}

	return out
}

func TestCostUsage_Rows(t *testing.T) {
	f := newCostFixture(t)
	reader := f.users["reader"]

	t.Run("rows with an unusable cache count are counted apart, without their cache count", func(t *testing.T) {
		var sum costUsageRow

		for _, r := range f.costRows(t, reader, nil) {
			if r.model != "m1" {
				continue
			}

			sum.ledgerRows += r.ledgerRows
			sum.prompt += r.prompt
			sum.cacheRead.Int64 += r.cacheRead.Int64
			sum.badRows += r.badRows
			sum.badPrompt += r.badPrompt
		}

		// alice 100/40 and bob 200/0 are usable; alice's 60 > 50 and erin's NULL are not.
		if sum.ledgerRows != 4 || sum.prompt != 361 || sum.cacheRead.Int64 != 40 || sum.badRows != 2 || sum.badPrompt != 61 {
			t.Errorf("m1 lines: %+v", sum)
		}
	})

	t.Run("pages lose and repeat nothing", func(t *testing.T) {
		// Earlier days of bob's, so pages read several day windows.
		for key, k := range f.keys {
			if k.user == f.users["bob"] {
				mustExec(t, f.db, `
					INSERT INTO api.group_daily_usage (usage_date, user_id, org_unit_id, team_ids, workspace,
					    endpoint_type, endpoint_name, model_name, api_key_id, requests, total_tokens, prompt_tokens, completion_tokens)
					SELECT api.billing_today() - d, $1, $2, ARRAY[$3]::integer[], $4, 'endpoint', $5, 'm' || (d % 3), $6, 1, d, d, 0
					FROM generate_series(1, 12) d`,
					k.user, f.units["Q"], f.teams["T2"], saWorkspace, f.endpoint, key)
			}
		}

		for _, dim := range []any{nil, "user", "team", "department", "date"} {
			all := f.costPage(t, reader, dim, nil, nil)
			if len(all) < 3 {
				t.Fatalf("dimension %v: %d lines, want several", dim, len(all))
			}

			// Daily detail lists newest day first: usage_date descends and,
			// within the same day, the remaining key columns ascend under the
			// database collation used by api.get_cost_usage.
			if all[0][0] <= all[len(all)-1][0] {
				t.Fatalf("dimension %v: first date %q, last date %q; want newest day strictly before oldest", dim, all[0][0], all[len(all)-1][0])
			}

			for i := 1; i < len(all); i++ {
				prev, cur := all[i-1], all[i]
				if prev[0] < cur[0] {
					t.Fatalf("dimension %v: %q before %q, want usage_date DESC", dim, prev[0], cur[0])
				}

				if prev[0] == cur[0] {
					var asc bool
					if err := f.db.QueryRow(
						`SELECT ($1::text, $2::text, $3::text, $4::text, $5::text) < ($6::text, $7::text, $8::text, $9::text, $10::text)`,
						prev[1], prev[2], prev[3], prev[4], prev[5],
						cur[1], cur[2], cur[3], cur[4], cur[5],
					).Scan(&asc); err != nil {
						t.Fatalf("comparing intra-day keys: %v", err)
					}

					if !asc {
						t.Fatalf("dimension %v: %s keys %v then %v, want intra-day keys ascending", dim, prev[0], prev[1:6], cur[1:6])
					}
				}
			}

			for _, size := range []int{1, 2, 5} {
				var got [][]string

				var after []string

				for n := 0; n < 100; n++ {
					page := f.costPage(t, reader, dim, size, after)
					if len(page) > size {
						t.Fatalf("page of %d lines, limit %d", len(page), size)
					}

					got = append(got, page...)
					if len(page) < size {
						break
					}

					after = page[len(page)-1][:6]
				}

				if !equalLines(got, all) {
					t.Errorf("dimension %v, pages of %d: %v, want %v", dim, size, got, all)
				}
			}
		}

		_, err := execAs(t, f.db, reader, `SELECT * FROM api.get_cost_usage('2026-01-01', '2026-01-31', p_after => ARRAY['2026-01-01'])`)
		wantErr(t, "p_after without p_limit", err, "10357")
	})

	t.Run("labels are display names; the no-group keys have none", func(t *testing.T) {
		labels := map[string]string{}
		for _, r := range f.costRows(t, reader, "department") {
			labels[r.key.String] = r.label.String
			if (r.key.String == "_app" || r.key.String == "_none") && r.label.Valid {
				t.Errorf("label of %s = %q, want NULL", r.key.String, r.label.String)
			}
		}

		if labels[f.names["P"]] != "Dept P" || labels[f.names["Q"]] != "Dept Q" {
			t.Errorf("department labels: %v", labels)
		}

		for _, r := range f.costRows(t, reader, nil) {
			if r.key.Valid || r.label.Valid {
				t.Errorf("no dimension, key %v label %v; want NULL", r.key, r.label)
			}
		}
	})

	t.Run("bad parameters are refused with a code", func(t *testing.T) {
		for name, q := range map[string]string{
			"unknown dimension":     `SELECT * FROM api.get_cost_usage('2026-01-01', '2026-01-31', p_dimension => 'key')`,
			"key without dimension": `SELECT * FROM api.get_cost_usage('2026-01-01', '2026-01-31', p_within_key => 'x')`,
			"same dimension twice":  `SELECT * FROM api.get_cost_usage('2026-01-01', '2026-01-31', p_dimension => 'team', p_within_dim => 'team', p_within_key => 'x')`,
			"start after end":       `SELECT * FROM api.get_cost_usage('2026-02-01', '2026-01-31')`,
		} {
			_, err := execAs(t, f.db, reader, q)
			wantErr(t, name, err, "10357")
		}
	})

	t.Run("the last usage date is of readable usage only", func(t *testing.T) {
		var d sql.NullString

		if err := asUser(t, f.db, f.users["outsider"], nil, func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT api.get_cost_last_usage_date($1)::text`, f.wsB).Scan(&d)
		}); err != nil || d.Valid {
			t.Errorf("outsider: %v, %v; want NULL", d, err)
		}

		var today string
		if err := f.db.QueryRow(`SELECT api.billing_today()::text`).Scan(&today); err != nil {
			t.Fatal(err)
		}

		if err := asUser(t, f.db, f.users["alice"], nil, func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT api.get_cost_last_usage_date($1)::text`, f.wsB).Scan(&d)
		}); err != nil || d.String != today {
			t.Errorf("alice: %v, %v; want %s", d, err, today)
		}
	})

	t.Run("the helpers are not callable by API users", func(t *testing.T) {
		for _, q := range []string{
			`SELECT * FROM api.readable_group_usage('1970-01-01', '2999-12-31')`,
			`SELECT api.cost_dimension_label('team', 'x')`,
			`SELECT api.cost_breakdown_key(NULL, NULL, NULL, FALSE)`,
			`SELECT api.cost_consumer_key(NULL, NULL)`,
			`SELECT api.cost_department_key(1, NULL)`,
		} {
			_, err := execAs(t, f.db, reader, q)
			wantErr(t, q, err, "permission denied")
		}
	})
}

// costPage reads one page as text columns; the first six are the sort key
// p_after takes.
func (f *costFixture) costPage(t *testing.T, viewer string, dim, limit any, after []string) [][]string {
	t.Helper()

	var out [][]string

	var afterArg any
	if after != nil {
		afterArg = pq.Array(after)
	}

	if err := asUser(t, f.db, viewer, nil, func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT date::text, workspace, endpoint_type, endpoint_name, model, COALESCE(dim_key, ''),
			       concat_ws('|', dim_label, ledger_rows, total_tokens, prompt_tokens, completion_tokens, cache_read_tokens,
			                 bad_cache_rows, bad_cache_total_tokens, bad_cache_prompt_tokens, bad_cache_completion_tokens)
			FROM api.get_cost_usage('1970-01-01', '2999-12-31', p_dimension => $1, p_endpoint_name => $2,
			    p_limit => $3, p_after => $4)`, dim, f.endpoint, limit, afterArg)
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
		t.Fatalf("get_cost_usage page: %v", err)
	}

	return out
}

func equalLines(a, b [][]string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if strings.Join(a[i], "\x00") != strings.Join(b[i], "\x00") {
			return false
		}
	}

	return true
}
