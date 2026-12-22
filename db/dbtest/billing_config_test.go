package dbtest

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// billingTarget is a target key of the billing RPCs.
type billingTarget struct {
	ws, typ, name, model string
}

type billingPrice struct {
	currency, mode         string
	unified, input, output any
	cacheRead              any
	effectiveFrom          string // "" is today
	enabled                bool
}

type billingTargetRow struct {
	endpointType, endpointName, model string
	inLedger, endpointExists, enabled bool
	status                            string
	priceVersion                      sql.NullInt64
	currency                          sql.NullString
	effectiveFrom                     sql.NullString
	hasVersions                       bool
	firstUsageDate                    sql.NullString
}

type priceVersionRow struct {
	version       int64
	currency      sql.NullString
	mode          sql.NullString
	unified       sql.NullString
	input         sql.NullString
	output        sql.NullString
	cacheRead     sql.NullString
	effectiveFrom string
	enabled       bool
	current       bool
}

func createBillingWorkspace(t *testing.T, db *sql.DB) string {
	t.Helper()

	name := newOrgName("billing-ws")
	// Replica mode skips the one-workspace limit of this build; the RPCs
	// filter by workspace on their own, which needs a second one to show.
	require.NoError(t, execWithContext(t, db, nil, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}

		_, err := tx.Exec(`
			INSERT INTO api.workspaces (api_version, kind, metadata)
			VALUES ('v1', 'Workspace',
				ROW($1, NULL, NULL, NULL, now(), now(), '{}'::json, '{}'::json)::api.metadata)`, name)

		return err
	}))

	t.Cleanup(func() {
		purgeBilling(db, `workspace = $1`, name)
		_, _ = db.Exec(`DELETE FROM api.group_daily_usage WHERE workspace = $1`, name)
		_, _ = db.Exec(`DELETE FROM api.workspaces WHERE (metadata).name = $1`, name)
	})

	return name
}

// purgeBilling deletes the price versions and switches matching where. The
// versions table refuses DELETE; replica mode skips that guard, as it does for
// the workspace insert above.
func purgeBilling(db *sql.DB, where string, arg any) {
	tx, err := db.Begin()
	if err != nil {
		return
	}

	defer func() { _ = tx.Rollback() }()

	for _, table := range []string{"billing_price_versions", "billing_metered_targets"} {
		if _, err := tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
			return
		}

		if _, err := tx.Exec(`DELETE FROM api.`+table+` WHERE `+where, arg); err != nil {
			return
		}
	}

	_ = tx.Commit()
}

// createBillingRole stores a custom role holding permissions.
func createBillingRole(t *testing.T, db *sql.DB, permissions ...string) string {
	t.Helper()

	name := newOrgName("billing-role")
	_, err := db.Exec(`
		INSERT INTO api.roles (api_version, kind, metadata, spec)
		VALUES ('v1', 'Role',
			ROW($1, NULL, NULL, NULL, now(), now(), '{}'::json, '{}'::json)::api.metadata,
			ROW(NULL, $2::text[]::api.permission_action[])::api.role_spec)`, name, pq.Array(permissions))
	require.NoError(t, err)

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.role_assignments WHERE (spec).role = $1`, name)
		_, _ = db.Exec(`DELETE FROM api.roles WHERE (metadata).name = $1`, name)
	})

	return name
}

// billingUser creates a user holding permissions globally; none for no role.
func billingUser(t *testing.T, db *sql.DB, permissions ...string) string {
	t.Helper()

	name := newOrgName("billing-user")
	user := CreateTestUser(t, name, name+"@billing.test.local", "password123")

	if len(permissions) > 0 {
		assignUser(t, user.ID, createBillingRole(t, db, permissions...))
	}

	return user.ID
}

func asBillingUser(t *testing.T, db *sql.DB, userID string, fn func(*sql.Tx) error) error {
	t.Helper()

	return execWithContext(t, db, []SetContextFunc{setUserContext(userID), setJwtSecretContext()}, fn)
}

// billingErrCode returns the code of an error raised in the {code, message,
// hint} shape, or "" for any other error.
func billingErrCode(err error) string {
	var pqErr *pq.Error
	if !errors.As(err, &pqErr) || pqErr.Code != "PGRST" {
		return ""
	}

	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Hint    string `json:"hint"`
	}
	if json.Unmarshal([]byte(pqErr.Message), &body) != nil || body.Message == "" || body.Hint == "" {
		return ""
	}

	return body.Code
}

func requireBillingErr(t *testing.T, what string, err error, code string) {
	t.Helper()

	if got := billingErrCode(err); got != code {
		t.Fatalf("%s: got error %v (code %q), want code %s", what, err, got, code)
	}
}

func setMetering(t *testing.T, db *sql.DB, userID string, tg billingTarget, enabled bool) error {
	t.Helper()

	return asBillingUser(t, db, userID, func(tx *sql.Tx) error {
		var got bool
		if err := tx.QueryRow(`SELECT enabled FROM api.set_target_metering($1, $2, $3, $4, $5)`,
			tg.ws, tg.typ, tg.name, tg.model, enabled).Scan(&got); err != nil {
			return err
		}

		if got != enabled {
			return fmt.Errorf("set_target_metering returned enabled=%v, want %v", got, enabled)
		}

		return nil
	})
}

// addPrice appends a version and returns its version and stored effective_from.
func addPrice(t *testing.T, db *sql.DB, userID string, tg billingTarget, p billingPrice) (int64, string, error) {
	t.Helper()

	var version int64
	var from string
	err := asBillingUser(t, db, userID, func(tx *sql.Tx) error {
		return tx.QueryRow(`
			SELECT version, effective_from::text FROM api.add_price_version(
				p_workspace := $1, p_endpoint_type := $2, p_endpoint_name := $3, p_model := $4,
				p_currency := $5, p_mode := $6, p_effective_from := COALESCE($7::date, api.billing_today()),
				p_unified := $8, p_input := $9, p_output := $10, p_cache_read := $11, p_enabled := $12)`,
			tg.ws, tg.typ, tg.name, tg.model, nullable(p.currency), nullable(p.mode), nullable(p.effectiveFrom),
			p.unified, p.input, p.output, p.cacheRead, p.enabled).Scan(&version, &from)
	})

	return version, from, err
}

func listTargets(t *testing.T, db *sql.DB, userID, ws string) (map[string]billingTargetRow, error) {
	t.Helper()

	out := map[string]billingTargetRow{}
	err := asBillingUser(t, db, userID, func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT endpoint_type, endpoint_name, model, in_ledger, endpoint_exists, enabled, status,
			       price_version, currency, effective_from::text, has_versions, first_usage_date::text
			FROM api.list_billing_targets($1)`, ws)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var r billingTargetRow
			if err := rows.Scan(&r.endpointType, &r.endpointName, &r.model, &r.inLedger, &r.endpointExists,
				&r.enabled, &r.status, &r.priceVersion, &r.currency, &r.effectiveFrom,
				&r.hasVersions, &r.firstUsageDate); err != nil {
				return err
			}

			out[r.endpointType+"/"+r.endpointName+"/"+r.model] = r
		}

		return rows.Err()
	})

	return out, err
}

func listVersions(t *testing.T, db *sql.DB, userID string, tg billingTarget) ([]priceVersionRow, error) {
	t.Helper()

	var out []priceVersionRow
	err := asBillingUser(t, db, userID, func(tx *sql.Tx) error {
		rows, err := tx.Query(`
			SELECT version, currency, mode, unified::text, input::text, output::text, cache_read::text,
			       effective_from::text, enabled, current
			FROM api.list_price_versions($1, $2, $3, $4)`, tg.ws, tg.typ, tg.name, tg.model)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var r priceVersionRow
			if err := rows.Scan(&r.version, &r.currency, &r.mode, &r.unified, &r.input, &r.output, &r.cacheRead,
				&r.effectiveFrom, &r.enabled, &r.current); err != nil {
				return err
			}

			out = append(out, r)
		}

		return rows.Err()
	})

	return out, err
}

func dbToday(t *testing.T, db *sql.DB, offsetDays int) string {
	t.Helper()

	var d string
	require.NoError(t, db.QueryRow(`SELECT (date_trunc('day', now())::date + $1::int)::text`, offsetDays).Scan(&d))

	return d
}

// seedLedger records usage of tg today, which makes it a candidate.
func seedLedger(t *testing.T, db *sql.DB, tg billingTarget) {
	t.Helper()

	_, err := db.Exec(`
		INSERT INTO api.group_daily_usage (usage_date, workspace, endpoint_type, endpoint_name, model_name, requests, total_tokens)
		VALUES (CURRENT_DATE, $1, $2, $3, $4, 1, 10)`, tg.ws, tg.typ, tg.name, tg.model)
	require.NoError(t, err)
}

// disabled is a version that stops pricing; it takes no currency, mode or price.
func disabled() billingPrice {
	return billingPrice{enabled: false}
}

func unified(price string) billingPrice {
	return billingPrice{currency: "CNY", mode: "unified", unified: price, enabled: true}
}

func TestBillingMeteringAndVersions(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")
	tg := billingTarget{ws, "endpoint", "ep-a", "qwen"}
	seedLedger(t, db, tg)
	today, tomorrow := dbToday(t, db, 0), dbToday(t, db, 1)

	t.Run("a target with no row is not metered and takes no price", func(t *testing.T) {
		_, _, err := addPrice(t, db, manager, tg, unified("1"))
		requireBillingErr(t, "add price to an unmetered target", err, "10351")
	})

	require.NoError(t, setMetering(t, db, manager, tg, true))

	var first, sameDay, future int64
	t.Run("append versions", func(t *testing.T) {
		var err error
		var from string
		first, from, err = addPrice(t, db, manager, tg, unified("1"))
		require.NoError(t, err)
		assert.Equal(t, today, from)

		_, _, err = addPrice(t, db, manager, tg, unified("1.5"))
		require.NoError(t, err)

		sameDay, from, err = addPrice(t, db, manager, tg, billingPrice{
			currency: "usd", mode: "split", input: "2", output: "8", cacheRead: "0.5",
			effectiveFrom: today, enabled: true})
		require.NoError(t, err)
		assert.Equal(t, today, from)
		assert.Greater(t, sameDay, first)

		future, from, err = addPrice(t, db, manager, tg, billingPrice{
			currency: "CNY", mode: "unified", unified: "3", effectiveFrom: tomorrow, enabled: true})
		require.NoError(t, err)
		assert.Equal(t, tomorrow, from, "a future date is kept")
	})

	t.Run("history is newest first and the last version of today is current", func(t *testing.T) {
		versions, err := listVersions(t, db, manager, tg)
		require.NoError(t, err)
		require.Len(t, versions, 4)

		assert.Equal(t, future, versions[0].version)
		assert.Equal(t, tomorrow, versions[0].effectiveFrom)
		assert.False(t, versions[0].current, "a future version is not in force")

		assert.Equal(t, sameDay, versions[1].version)
		assert.True(t, versions[1].current, "the highest version of today wins")
		assert.Equal(t, "USD", versions[1].currency.String, "currency is stored upper case")
		assert.Equal(t, "split", versions[1].mode.String)
		assert.Equal(t, "0.5", versions[1].cacheRead.String)
		assert.False(t, versions[1].unified.Valid)

		for _, v := range versions[2:] {
			assert.Less(t, v.version, sameDay)
			assert.Equal(t, today, v.effectiveFrom)
			assert.False(t, v.current)
		}
		assert.Equal(t, first, versions[3].version)

		targets, err := listTargets(t, db, manager, ws)
		require.NoError(t, err)
		got := targets["endpoint/ep-a/qwen"]
		assert.True(t, got.enabled)
		assert.True(t, got.hasVersions)
		assert.Equal(t, today, got.firstUsageDate.String, "the ledger was seeded today")
		assert.Equal(t, "priced", got.status)
		assert.Equal(t, sameDay, got.priceVersion.Int64)
		assert.Equal(t, "USD", got.currency.String)
	})

	t.Run("a disabled version leaves the target unpriced", func(t *testing.T) {
		_, from, err := addPrice(t, db, manager, tg, disabled())
		require.NoError(t, err)
		assert.Equal(t, today, from)

		targets, err := listTargets(t, db, manager, ws)
		require.NoError(t, err)
		got := targets["endpoint/ep-a/qwen"]
		assert.Equal(t, "unpriced", got.status)
		assert.False(t, got.priceVersion.Valid)

		versions, err := listVersions(t, db, manager, tg)
		require.NoError(t, err)
		require.Len(t, versions, 5)
		for _, v := range versions {
			assert.False(t, v.current, "version %d", v.version)
		}
		assert.False(t, versions[1].enabled, "the disabled version is the newest of today")
		assert.False(t, versions[1].currency.Valid, "a disabled version has no currency")
		assert.False(t, versions[1].mode.Valid, "a disabled version has no mode")
		assert.False(t, versions[1].unified.Valid || versions[1].input.Valid || versions[1].output.Valid || versions[1].cacheRead.Valid,
			"a disabled version has no price")
		assert.True(t, versions[2].enabled, "older versions keep enabled")

		// Re-enabling is a new version too.
		reenabled, _, err := addPrice(t, db, manager, tg, unified("0"))
		require.NoError(t, err)
		targets, err = listTargets(t, db, manager, ws)
		require.NoError(t, err)
		assert.Equal(t, "priced", targets["endpoint/ep-a/qwen"].status, "0 is a valid free price")
		assert.Equal(t, reenabled, targets["endpoint/ep-a/qwen"].priceVersion.Int64)
	})

	t.Run("metering off keeps the versions, and they apply again when on", func(t *testing.T) {
		require.NoError(t, setMetering(t, db, manager, tg, false))

		targets, err := listTargets(t, db, manager, ws)
		require.NoError(t, err)
		assert.False(t, targets["endpoint/ep-a/qwen"].enabled)
		assert.Equal(t, "not_metered", targets["endpoint/ep-a/qwen"].status)

		_, _, err = addPrice(t, db, manager, tg, unified("1"))
		requireBillingErr(t, "add price with metering off", err, "10351")

		require.NoError(t, setMetering(t, db, manager, tg, true))
		versions, err := listVersions(t, db, manager, tg)
		require.NoError(t, err)
		require.Len(t, versions, 6)

		targets, err = listTargets(t, db, manager, ws)
		require.NoError(t, err)
		assert.Equal(t, "priced", targets["endpoint/ep-a/qwen"].status)
		assert.Equal(t, versions[1].version, targets["endpoint/ep-a/qwen"].priceVersion.Int64)
	})
}

func TestBillingPriceValidation(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")
	tg := billingTarget{ws, "external-endpoint", "ext-a", "gpt"}
	require.NoError(t, setMetering(t, db, manager, tg, true))

	split := func(in, out, cache any) billingPrice {
		return billingPrice{currency: "CNY", mode: "split", input: in, output: out, cacheRead: cache,
			enabled: true}
	}

	cases := []struct {
		name  string
		price billingPrice
		code  string
	}{
		{"unknown mode", billingPrice{currency: "CNY", mode: "tiered", unified: "1", enabled: true}, "10352"},
		{"unified without its price", billingPrice{currency: "CNY", mode: "unified", enabled: true}, "10352"},
		{"unified with input", billingPrice{currency: "CNY", mode: "unified", unified: "1", input: "1", enabled: true}, "10352"},
		{"unified with cache_read", billingPrice{currency: "CNY", mode: "unified", unified: "1", cacheRead: "1", enabled: true}, "10352"},
		{"split without output", split("1", nil, nil), "10352"},
		{"split with unified", billingPrice{currency: "CNY", mode: "split", unified: "1", input: "1", output: "1", enabled: true}, "10352"},
		{"negative unified", unified("-0.01"), "10353"},
		{"negative cache_read", split("1", "1", "-1"), "10353"},
		{"NaN input", split("NaN", "1", nil), "10353"},
		{"infinite output", split("1", "Infinity", nil), "10353"},
		{"two letters", billingPrice{currency: "CN", mode: "unified", unified: "1", enabled: true}, "10354"},
		{"four letters", billingPrice{currency: "CNYY", mode: "unified", unified: "1", enabled: true}, "10354"},
		{"digits", billingPrice{currency: "1NY", mode: "unified", unified: "1", enabled: true}, "10354"},
		{"no currency", billingPrice{mode: "unified", unified: "1", enabled: true}, "10354"},
		{"no mode", billingPrice{currency: "CNY", unified: "1", enabled: true}, "10352"},
		{"disabled with currency", billingPrice{currency: "CNY"}, "10352"},
		{"disabled with mode", billingPrice{mode: "unified"}, "10352"},
		{"disabled with unified", billingPrice{unified: "1"}, "10352"},
		{"disabled with input and output", billingPrice{input: "1", output: "1"}, "10352"},
		{"disabled with cache_read", billingPrice{cacheRead: "1"}, "10352"},
		{"disabled with a full price", billingPrice{currency: "CNY", mode: "unified", unified: "1"}, "10352"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := addPrice(t, db, manager, tg, tc.price)
			requireBillingErr(t, tc.name, err, tc.code)
		})
	}

	t.Run("no effective date", func(t *testing.T) {
		err := asBillingUser(t, db, manager, func(tx *sql.Tx) error {
			_, err := tx.Exec(`SELECT api.add_price_version($1, $2, $3, $4, NULL, 'CNY', 'unified', 1)`,
				tg.ws, tg.typ, tg.name, tg.model)
			return err
		})
		requireBillingErr(t, "NULL effective_from", err, "10356")
	})

	t.Run("a disabled version needs only its date", func(t *testing.T) {
		_, _, err := addPrice(t, db, manager, tg, disabled())
		require.NoError(t, err)
	})

	t.Run("split without cache_read and zero prices are valid", func(t *testing.T) {
		_, _, err := addPrice(t, db, manager, tg, split("0", "0", nil))
		require.NoError(t, err)
	})

	t.Run("invalid target keys", func(t *testing.T) {
		for _, bad := range []billingTarget{
			{ws, "Endpoint", "ep", "m"},
			{ws, "endpoint", " ", "m"},
			{"no-such-workspace-" + newOrgName("x"), "endpoint", "ep", "m"},
		} {
			requireBillingErr(t, fmt.Sprintf("set_target_metering(%+v)", bad),
				setMetering(t, db, manager, bad, true), "10355")
		}
	})

	t.Run("the tables refuse invalid rows written directly", func(t *testing.T) {
		_, err := db.Exec(`
			INSERT INTO api.billing_price_versions (workspace, endpoint_type, endpoint_name, model, version, currency, mode, unified, effective_from)
			VALUES ($1, $2, $3, $4, 90, 'CNY', 'unified', 'NaN', CURRENT_DATE)`, tg.ws, tg.typ, tg.name, tg.model)
		require.Error(t, err)

		_, err = db.Exec(`
			INSERT INTO api.billing_price_versions (workspace, endpoint_type, endpoint_name, model, version, currency, mode, unified, effective_from)
			VALUES ($1, 'endpoint', 'never-metered', 'm', 90, 'CNY', 'unified', 1, CURRENT_DATE)`, tg.ws)
		require.Error(t, err, "a version needs its metered target row")

		for what, cols := range map[string]string{
			"a disabled row with a price":     `currency, mode, unified, enabled) VALUES ($1, $2, $3, $4, 'CNY', 'unified', 1, false`,
			"a disabled row with a currency":  `currency, enabled) VALUES ($1, $2, $3, $4, 'CNY', false`,
			"an enabled row with no currency": `mode, unified, enabled) VALUES ($1, $2, $3, $4, 'unified', 1, true`,
			"an enabled row with no mode":     `currency, unified, enabled) VALUES ($1, $2, $3, $4, 'CNY', 1, true`,
		} {
			_, err := db.Exec(`INSERT INTO api.billing_price_versions (workspace, endpoint_type, endpoint_name, model, version, effective_from, `+
				strings.Replace(cols, "VALUES ($1, $2, $3, $4, ", "VALUES ($1, $2, $3, $4, 90, CURRENT_DATE, ", 1)+`)`,
				tg.ws, tg.typ, tg.name, tg.model)
			require.Error(t, err, what)
		}

		_, err = db.Exec(`INSERT INTO api.billing_price_versions (workspace, endpoint_type, endpoint_name, model, version, effective_from, enabled)
			VALUES ($1, $2, $3, $4, 90, CURRENT_DATE, false)`, tg.ws, tg.typ, tg.name, tg.model)
		require.NoError(t, err, "a disabled row with only its date")
	})
}

func TestBillingAccessControl(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")
	tg := billingTarget{ws, "endpoint", "ep-acl", "m"}
	require.NoError(t, setMetering(t, db, manager, tg, true))
	_, _, err := addPrice(t, db, manager, tg, unified("1"))
	require.NoError(t, err)

	_, err = db.Exec(`
		INSERT INTO api.group_daily_usage (usage_date, workspace, endpoint_type, endpoint_name, model_name, requests, total_tokens)
		VALUES (CURRENT_DATE, $1, 'endpoint', 'ep-acl', 'm', 1, 10)`, ws)
	require.NoError(t, err)

	readers := map[string]string{
		"workspace:usage-read":   billingUser(t, db, "workspace:usage-read"),
		"global team_usage:read": billingUser(t, db, "team_usage:read"),
	}

	f := newOrgFixture(t)
	team := f.createTeam()
	teamReader := billingUser(t, db)
	seedRoleAssignment(t, db, roleAssignment{UserID: teamReader, Role: createBillingRole(t, db, "team_usage:read"), Team: team.Metadata.Name})
	readers["team_usage:read on one Team"] = teamReader

	for perm, reader := range readers {
		t.Run(perm+" reads but does not write", func(t *testing.T) {
			targets, err := listTargets(t, db, reader, ws)
			require.NoError(t, err)
			assert.True(t, targets["endpoint/ep-acl/m"].enabled)
			assert.Equal(t, "priced", targets["endpoint/ep-acl/m"].status)

			versions, err := listVersions(t, db, reader, tg)
			require.NoError(t, err)
			assert.Len(t, versions, 1)

			requireBillingErr(t, "set_target_metering", setMetering(t, db, reader, tg, false), "10350")
			_, _, err = addPrice(t, db, reader, tg, unified("2"))
			requireBillingErr(t, "add_price_version", err, "10350")
		})
	}

	t.Run("no permission: nothing", func(t *testing.T) {
		outsider := billingUser(t, db, "workspace:read", "endpoint:read")

		_, err := listTargets(t, db, outsider, ws)
		requireBillingErr(t, "list_billing_targets", err, "10350")
		_, err = listVersions(t, db, outsider, tg)
		requireBillingErr(t, "list_price_versions", err, "10350")
		requireBillingErr(t, "set_target_metering", setMetering(t, db, outsider, tg, false), "10350")
		_, _, err = addPrice(t, db, outsider, tg, unified("2"))
		requireBillingErr(t, "add_price_version", err, "10350")
	})

	t.Run("no session: nothing", func(t *testing.T) {
		err := execWithContext(t, db, nil, func(tx *sql.Tx) error {
			_, err := tx.Exec(`SELECT * FROM api.list_billing_targets($1)`, ws)
			return err
		})
		requireBillingErr(t, "anonymous list", err, "10350")
	})

	t.Run("admin manages billing", func(t *testing.T) {
		var adminID string
		require.NoError(t, db.QueryRow(`SELECT id FROM auth.users WHERE email = 'admin@neutree.local'`).Scan(&adminID))
		require.NoError(t, setMetering(t, db, adminID, billingTarget{ws, "endpoint", "ep-admin", "m"}, true))
	})

	t.Run("the tables are closed to API roles", func(t *testing.T) {
		for _, role := range []string{"api_user", "anonymous"} {
			for _, q := range []string{
				`SELECT count(*) FROM api.billing_metered_targets`,
				`SELECT count(*) FROM api.billing_price_versions`,
			} {
				var n int
				err := asBillingUser(t, db, manager, func(tx *sql.Tx) error {
					if _, err := tx.Exec("SET LOCAL ROLE " + role); err != nil {
						return err
					}
					return tx.QueryRow(q).Scan(&n)
				})
				if err == nil {
					assert.Zero(t, n, "%s as %s", q, role)
				}
			}

			err := asBillingUser(t, db, manager, func(tx *sql.Tx) error {
				if _, err := tx.Exec("SET LOCAL ROLE " + role); err != nil {
					return err
				}
				_, err := tx.Exec(`INSERT INTO api.billing_metered_targets (workspace, endpoint_type, endpoint_name, model, enabled)
					VALUES ($1, 'endpoint', 'direct', 'm', true)`, ws)
				return err
			})
			assert.Error(t, err, "direct insert as %s", role)

			err = asBillingUser(t, db, manager, func(tx *sql.Tx) error {
				if _, err := tx.Exec("SET LOCAL ROLE " + role); err != nil {
					return err
				}
				res, err := tx.Exec(`UPDATE api.billing_price_versions SET unified = 0 WHERE workspace = $1`, ws)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n != 0 {
					return nil
				}
				return errors.New("no row updated")
			})
			assert.Error(t, err, "direct update as %s", role)
		}
	})
}

func TestBillingWorkspaceIsolation(t *testing.T) {
	db := GetTestDB(t)
	wsA, wsB := createBillingWorkspace(t, db), createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")

	_, err := db.Exec(`
		INSERT INTO api.group_daily_usage (usage_date, workspace, endpoint_type, endpoint_name, model_name, requests, total_tokens)
		VALUES (CURRENT_DATE, $1, 'endpoint', 'shared-ep', 'm', 1, 10),
		       (CURRENT_DATE, $1, 'endpoint', 'only-a', 'm', 1, 10),
		       (CURRENT_DATE, $2, 'endpoint', 'shared-ep', 'm', 1, 10)`, wsA, wsB)
	require.NoError(t, err)
	insertServedModelsEndpoint(t, db, "live-b", wsB, `{"served_models":["mb"]}`, false)

	a := billingTarget{wsA, "endpoint", "shared-ep", "m"}
	b := billingTarget{wsB, "endpoint", "shared-ep", "m"}
	require.NoError(t, setMetering(t, db, manager, a, true))
	_, _, err = addPrice(t, db, manager, a, unified("1"))
	require.NoError(t, err)

	targetsA, err := listTargets(t, db, manager, wsA)
	require.NoError(t, err)
	targetsB, err := listTargets(t, db, manager, wsB)
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"endpoint/shared-ep/m", "endpoint/only-a/m"}, keys(targetsA))
	assert.ElementsMatch(t, []string{"endpoint/shared-ep/m", "endpoint/live-b/mb"}, keys(targetsB))
	assert.Equal(t, "priced", targetsA["endpoint/shared-ep/m"].status)
	assert.Equal(t, "not_metered", targetsB["endpoint/shared-ep/m"].status, "the same key in another workspace is its own target")

	versionsB, err := listVersions(t, db, manager, b)
	require.NoError(t, err)
	assert.Empty(t, versionsB)

	_, _, err = addPrice(t, db, manager, b, unified("1"))
	requireBillingErr(t, "price the other workspace's target", err, "10351")
}

func keys(m map[string]billingTargetRow) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	return out
}

func TestBillingCandidates(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")

	_, err := db.Exec(`
		INSERT INTO api.group_daily_usage (usage_date, workspace, endpoint_type, endpoint_name, model_name, requests, total_tokens)
		VALUES (CURRENT_DATE - 30, $1, 'endpoint', 'gone-ep', 'old-model', 1, 10),
		       (CURRENT_DATE, $1, 'endpoint', 'live-ep', 'served', 1, 10),
		       (CURRENT_DATE - 1, $1, 'endpoint', 'live-ep', 'served', 2, 20),
		       (CURRENT_DATE, $1, '', 'unknown', '', 1, 10)`, ws)
	require.NoError(t, err)

	id := insertServedModelsEndpoint(t, db, "live-ep", ws, `{"served_models":["served","alias"]}`, false)
	insertServedModelsEndpoint(t, db, "deleting-ep", ws, `{"served_models":["x"]}`, true)

	var extID int
	require.NoError(t, db.QueryRow(`
		INSERT INTO api.external_endpoints (api_version, kind, metadata, spec)
		VALUES ('v1', 'ExternalEndpoint',
			jsonb_populate_record(NULL::api.metadata, jsonb_build_object('name', 'ext-ep', 'workspace', $1::text)),
			jsonb_populate_record(NULL::api.external_endpoint_spec, '{
				"upstreams": [{"name": "public", "upstream": {"url": "https://upstream.example.com"}, "model_mapping": {"ext-model": "u"}}]
			}'::jsonb))
		RETURNING id`, ws).Scan(&extID))
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM api.external_endpoints WHERE id = $1`, extID) })

	targets, err := listTargets(t, db, manager, ws)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"endpoint/gone-ep/old-model",
		"endpoint/live-ep/served",
		"external-endpoint/ext-ep/ext-model",
	}, keys(targets))

	assert.True(t, targets["endpoint/gone-ep/old-model"].inLedger)
	assert.False(t, targets["endpoint/gone-ep/old-model"].endpointExists)
	assert.Equal(t, dbToday(t, db, -30), targets["endpoint/gone-ep/old-model"].firstUsageDate.String)
	assert.Equal(t, dbToday(t, db, -1), targets["endpoint/live-ep/served"].firstUsageDate.String, "the earliest day of the target")
	assert.False(t, targets["external-endpoint/ext-ep/ext-model"].firstUsageDate.Valid, "no usage, no first day")
	for k, r := range targets {
		assert.False(t, r.hasVersions, k)
	}
	assert.True(t, targets["endpoint/live-ep/served"].inLedger)
	assert.True(t, targets["endpoint/live-ep/served"].endpointExists)
	assert.False(t, targets["external-endpoint/ext-ep/ext-model"].inLedger)
	assert.True(t, targets["external-endpoint/ext-ep/ext-model"].endpointExists)

	t.Run("a target can be priced before it has usage", func(t *testing.T) {
		ext := billingTarget{ws, "external-endpoint", "ext-ep", "ext-model"}
		require.NoError(t, setMetering(t, db, manager, ext, true))
		_, _, err := addPrice(t, db, manager, ext, unified("1"))
		require.NoError(t, err)
	})

	t.Run("an endpoint deleted and recreated under its name keeps its configuration", func(t *testing.T) {
		live := billingTarget{ws, "endpoint", "live-ep", "served"}
		require.NoError(t, setMetering(t, db, manager, live, true))
		version, _, err := addPrice(t, db, manager, live, unified("2"))
		require.NoError(t, err)

		_, err = db.Exec(`DELETE FROM api.endpoints WHERE id = $1`, id)
		require.NoError(t, err)

		targets, err := listTargets(t, db, manager, ws)
		require.NoError(t, err)
		got := targets["endpoint/live-ep/served"]
		assert.True(t, got.inLedger, "a deleted endpoint stays a candidate through the ledger")
		assert.False(t, got.endpointExists)
		assert.Equal(t, "priced", got.status)

		insertServedModelsEndpoint(t, db, "live-ep", ws, `{"served_models":["served"]}`, false)
		targets, err = listTargets(t, db, manager, ws)
		require.NoError(t, err)
		got = targets["endpoint/live-ep/served"]
		assert.True(t, got.endpointExists)
		assert.True(t, got.enabled)
		assert.Equal(t, "priced", got.status)
		assert.Equal(t, version, got.priceVersion.Int64)
	})
}

// The effective date is cut in the zone the ledger's usage_date is cut in,
// whatever zone the caller's session uses.
func TestBillingTodayFollowsLedgerDay(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")
	tg := billingTarget{ws, "endpoint", "ep-tz", "m"}
	require.NoError(t, setMetering(t, db, manager, tg, true))

	var zone, ledgerDay, billingDay string
	require.NoError(t, db.QueryRow(`SELECT current_setting('TimeZone'), date_trunc('day', now())::date::text, api.billing_today()::text`).
		Scan(&zone, &ledgerDay, &billingDay))
	assert.Equal(t, ledgerDay, billingDay, "billing_today in a default session is the ledger's day (zone %s)", zone)

	// One of the two zones is on another date than the default zone now.
	var other string
	require.NoError(t, db.QueryRow(`
		SELECT z FROM unnest(ARRAY['Pacific/Kiritimati', 'Etc/GMT+12']) z
		WHERE (now() AT TIME ZONE z)::date <> date_trunc('day', now())::date LIMIT 1`).Scan(&other))

	// A second version: past dates are refused, today is not.
	_, _, err := addPrice(t, db, manager, tg, unified("1"))
	require.NoError(t, err)

	yesterday := dbToday(t, db, -1)
	add := func(day string) (string, string, error) {
		var stored, sessionDay string
		err := asBillingUser(t, db, manager, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`SELECT set_config('TimeZone', $1, true)`, other); err != nil {
				return err
			}
			if err := tx.QueryRow(`SELECT CURRENT_DATE::text`).Scan(&sessionDay); err != nil {
				return err
			}
			return tx.QueryRow(`SELECT effective_from::text FROM api.add_price_version($1, $2, $3, $4, $5::date, 'CNY', 'unified', 1)`,
				tg.ws, tg.typ, tg.name, tg.model, day).Scan(&stored)
		})

		return stored, sessionDay, err
	}

	stored, sessionDay, err := add(ledgerDay)
	require.NoError(t, err, "the ledger's today is not in the past, whatever the session's date (%s)", other)
	require.NotEqual(t, ledgerDay, sessionDay, "the session zone %s must be on another date for this check", other)
	assert.Equal(t, ledgerDay, stored)

	_, _, err = add(yesterday)
	requireBillingErr(t, "the ledger's yesterday, even if it is the session's today", err, "10359")
}

// PostgREST passes the errors on as {code, message, hint} with their status.
func TestBillingErrorsThroughPostgREST(t *testing.T) {
	waitForPostgREST(t)

	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)

	user := createGoTrueTestUser(t, "billing-rest", "testpassword")
	assignUser(t, user.ID, createBillingRole(t, db, "billing:manage"))
	reader := createGoTrueTestUser(t, "billing-rest-reader", "testpassword")
	assignUser(t, reader.ID, createBillingRole(t, db, "workspace:usage-read"))

	call := func(email, fn, body string) (int, map[string]any) {
		session := gotruePasswordLogin(t, email, "testpassword")
		req, err := http.NewRequest(http.MethodPost, GetPostgRESTURL()+"/rpc/"+fn, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Profile", "api")
		req.Header.Set("Accept-Profile", "api")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+session.AccessToken)

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		raw, _ := io.ReadAll(resp.Body)
		out := map[string]any{}
		_ = json.Unmarshal(raw, &out)

		return resp.StatusCode, out
	}

	target := fmt.Sprintf(`"p_workspace": %q, "p_endpoint_type": "endpoint", "p_endpoint_name": "rest-ep", "p_model": "m"`, ws)
	price := `"p_currency": "CNY", "p_mode": "unified", "p_unified": 1, "p_effective_from": "` + time.Now().Format("2006-01-02") + `"`

	status, body := call(user.Email, "add_price_version", "{"+target+", "+price+"}")
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "10351", body["code"])
	assert.NotEmpty(t, body["message"])
	assert.NotEmpty(t, body["hint"])

	status, body = call(reader.Email, "set_target_metering", "{"+target+`, "p_enabled": true}`)
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "10350", body["code"])

	status, _ = call(user.Email, "set_target_metering", "{"+target+`, "p_enabled": true}`)
	require.Equal(t, http.StatusOK, status)

	status, body = call(user.Email, "add_price_version", "{"+target+`, "p_currency": "CNY", "p_mode": "unified", "p_unified": -1, "p_effective_from": "2000-01-01"}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "10353", body["code"])

	status, body = call(user.Email, "add_price_version", "{"+target+", "+price+"}")
	require.Equal(t, http.StatusOK, status, "%v", body)
	assert.Equal(t, "unified", body["mode"])

	status, body = call(user.Email, "add_price_version", "{"+target+`, "p_effective_from": "2000-01-01", "p_enabled": false}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "10359", body["code"])
	assert.NotEmpty(t, body["hint"])

	status, body = call(user.Email, "add_price_version", "{"+target+`, "p_effective_from": "`+time.Now().Format("2006-01-02")+`", "p_enabled": false}`)
	require.Equal(t, http.StatusOK, status, "%v", body)
	assert.Nil(t, body["currency"])
	assert.Nil(t, body["mode"])
	assert.Equal(t, false, body["enabled"])

	status, body = call(user.Email, "add_price_version", "{"+target+`, "p_currency": "CNY", "p_effective_from": "2000-01-01", "p_enabled": false}`)
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "10352", body["code"])

	status, _ = call(reader.Email, "list_price_versions", "{"+target+"}")
	assert.Equal(t, http.StatusOK, status)
}

// The UI reads "today" from api.billing_today, so it must be callable by a
// signed-in user and match the day add_price_version cuts in, whatever zone
// the request asks for.
func TestBillingTodayRPC(t *testing.T) {
	waitForPostgREST(t)

	db := GetTestDB(t)
	user := createGoTrueTestUser(t, "billing-today", "testpassword")
	session := gotruePasswordLogin(t, user.Email, "testpassword")

	get := func(token, prefer string) (int, string) {
		req, err := http.NewRequest(http.MethodGet, GetPostgRESTURL()+"/rpc/billing_today", nil)
		require.NoError(t, err)
		req.Header.Set("Accept-Profile", "api")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if prefer != "" {
			req.Header.Set("Prefer", prefer)
		}

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()

		raw, _ := io.ReadAll(resp.Body)

		return resp.StatusCode, string(raw)
	}

	var ledgerDay string
	require.NoError(t, db.QueryRow(`SELECT date_trunc('day', now())::date::text`).Scan(&ledgerDay))

	// One of the two zones is on another date than the default zone now.
	var other string
	require.NoError(t, db.QueryRow(`
		SELECT z FROM unnest(ARRAY['Pacific/Kiritimati', 'Etc/GMT+12']) z
		WHERE (now() AT TIME ZONE z)::date <> date_trunc('day', now())::date LIMIT 1`).Scan(&other))

	for _, prefer := range []string{"", "timezone=" + other} {
		status, body := get(session.AccessToken, prefer)
		require.Equal(t, http.StatusOK, status, "Prefer %q: %s", prefer, body)

		var day string
		require.NoError(t, json.Unmarshal([]byte(body), &day), body)
		assert.Equal(t, ledgerDay, day, "Prefer %q", prefer)
	}

	status, body := get("", "")
	assert.NotEqual(t, http.StatusOK, status, "an anonymous request must be refused: %s", body)
}
