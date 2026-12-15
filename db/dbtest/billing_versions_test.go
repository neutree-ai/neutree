package dbtest

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// versionRows reads the stored versions of a target, oldest first.
func versionRows(t *testing.T, db *sql.DB, tg billingTarget) []struct {
	version       int
	enabled       bool
	effectiveFrom string
	createdBy     sql.NullString
} {
	t.Helper()

	rows, err := db.Query(`
		SELECT version, enabled, effective_from::text, created_by::text
		FROM api.billing_price_versions
		WHERE workspace = $1 AND endpoint_type = $2 AND endpoint_name = $3 AND model = $4
		ORDER BY version`, tg.ws, tg.typ, tg.name, tg.model)
	require.NoError(t, err)

	defer rows.Close()

	var out []struct {
		version       int
		enabled       bool
		effectiveFrom string
		createdBy     sql.NullString
	}

	for rows.Next() {
		var r struct {
			version       int
			enabled       bool
			effectiveFrom string
			createdBy     sql.NullString
		}
		require.NoError(t, rows.Scan(&r.version, &r.enabled, &r.effectiveFrom, &r.createdBy))
		out = append(out, r)
	}

	require.NoError(t, rows.Err())

	return out
}

func TestBillingVersionsCountFromOnePerTarget(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")
	a := billingTarget{ws, "endpoint", "ep-a", "m"}
	b := billingTarget{ws, "endpoint", "ep-b", "m"}

	for _, tg := range []billingTarget{a, b} {
		require.NoError(t, setMetering(t, db, manager, tg, true))
	}

	for i, tg := range []billingTarget{a, a, a, b} {
		version, _, err := addPrice(t, db, manager, tg, unified(fmt.Sprint(i+1)))
		require.NoError(t, err)

		want := map[int]int64{0: 1, 1: 2, 2: 3, 3: 1}[i]
		assert.Equal(t, want, version, "append %d to %s", i, tg.name)
	}

	versions, err := listVersions(t, db, manager, a)
	require.NoError(t, err)
	require.Len(t, versions, 3)
	assert.Equal(t, int64(3), versions[0].version, "newest first")
	assert.True(t, versions[0].current, "the highest version of the day wins")

	t.Run("a repeated version number is refused", func(t *testing.T) {
		_, err := db.Exec(`
			INSERT INTO api.billing_price_versions (workspace, endpoint_type, endpoint_name, model, version, effective_from, enabled)
			VALUES ($1, $2, $3, $4, 2, CURRENT_DATE, false)`, a.ws, a.typ, a.name, a.model)
		require.Error(t, err)
	})
}

func TestBillingVersionsConcurrentAppend(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")
	tg := billingTarget{ws, "endpoint", "ep-race", "m"}
	require.NoError(t, setMetering(t, db, manager, tg, true))

	const n = 8

	var wg sync.WaitGroup

	errs := make([]error, n)

	for i := 0; i < n; i++ {
		wg.Add(1)

		go func(i int) {
			defer wg.Done()

			_, _, errs[i] = addPrice(t, db, manager, tg, unified(fmt.Sprint(i+1)))
		}(i)
	}

	wg.Wait()

	for i, err := range errs {
		require.NoError(t, err, "append %d", i)
	}

	var got []int
	for _, r := range versionRows(t, db, tg) {
		got = append(got, r.version)
	}

	assert.Equal(t, []int{1, 2, 3, 4, 5, 6, 7, 8}, got, "no number is repeated or skipped")
}

func TestBillingVersionsAppendOnly(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")
	tg := billingTarget{ws, "endpoint", "ep-ao", "m"}
	require.NoError(t, setMetering(t, db, manager, tg, true))

	_, _, err := addPrice(t, db, manager, tg, unified("1"))
	require.NoError(t, err)

	t.Run("update is refused", func(t *testing.T) {
		_, err := db.Exec(`UPDATE api.billing_price_versions SET unified = 9 WHERE workspace = $1`, ws)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "append-only")

		_, err = db.Exec(`UPDATE api.billing_price_versions SET effective_from = effective_from + 1 WHERE workspace = $1`, ws)
		require.Error(t, err)
	})

	t.Run("delete is refused", func(t *testing.T) {
		_, err := db.Exec(`DELETE FROM api.billing_price_versions WHERE workspace = $1`, ws)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "append-only")
	})

	t.Run("insert still works", func(t *testing.T) {
		version, _, err := addPrice(t, db, manager, tg, unified("2"))
		require.NoError(t, err)
		assert.Equal(t, int64(2), version)
	})

	t.Run("the stored rows are unchanged", func(t *testing.T) {
		rows := versionRows(t, db, tg)
		require.Len(t, rows, 2)
	})

	t.Run("replica mode skips the guard for cleanup", func(t *testing.T) {
		require.NoError(t, execWithContext(t, db, nil, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}

			_, err := tx.Exec(`DELETE FROM api.billing_price_versions WHERE workspace = $1`, ws)

			return err
		}))
		assert.Empty(t, versionRows(t, db, tg))
	})
}

// endpointFixture is a priced target on endpoint "ep-a" plus targets the
// deletion must leave alone.
type endpointFixture struct {
	ws      string
	manager string
	// priced: latest version enabled. stopped: latest disabled. empty: no version.
	priced, stopped, empty billingTarget
	otherEndpoint          billingTarget // same model on another endpoint
	otherType              billingTarget // same name, other endpoint type
	otherWorkspace         billingTarget // same name, other workspace
}

func newEndpointFixture(t *testing.T, db *sql.DB, typ string) *endpointFixture {
	t.Helper()

	ws := createBillingWorkspace(t, db)
	wsOther := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")

	otherTyp := "external-endpoint"
	if typ == otherTyp {
		otherTyp = "endpoint"
	}

	f := &endpointFixture{
		ws: ws, manager: manager,
		priced:         billingTarget{ws, typ, "ep-a", "m-priced"},
		stopped:        billingTarget{ws, typ, "ep-a", "m-stopped"},
		empty:          billingTarget{ws, typ, "ep-a", "m-empty"},
		otherEndpoint:  billingTarget{ws, typ, "ep-b", "m-priced"},
		otherType:      billingTarget{ws, otherTyp, "ep-a", "m-priced"},
		otherWorkspace: billingTarget{wsOther, typ, "ep-a", "m-priced"},
	}

	for _, tg := range []billingTarget{f.priced, f.stopped, f.empty, f.otherEndpoint, f.otherType, f.otherWorkspace} {
		require.NoError(t, setMetering(t, db, manager, tg, true))
	}

	for _, tg := range []billingTarget{f.priced, f.stopped, f.otherEndpoint, f.otherType, f.otherWorkspace} {
		_, _, err := addPrice(t, db, manager, tg, unified("2"))
		require.NoError(t, err)
	}

	_, _, err := addPrice(t, db, manager, f.stopped, disabled())
	require.NoError(t, err)

	return f
}

func insertExternalEndpoint(t *testing.T, db *sql.DB, name, ws string) int {
	t.Helper()

	var id int
	require.NoError(t, db.QueryRow(`
		INSERT INTO api.external_endpoints (api_version, kind, metadata, spec)
		VALUES ('v1', 'ExternalEndpoint',
			jsonb_populate_record(NULL::api.metadata, jsonb_build_object('name', $1::text, 'workspace', $2::text)),
			jsonb_populate_record(NULL::api.external_endpoint_spec, '{
				"upstreams": [{"name": "public", "upstream": {"url": "https://upstream.example.com"}, "model_mapping": {"m-priced": "u"}}]
			}'::jsonb))
		RETURNING id`, name, ws).Scan(&id))
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM api.external_endpoints WHERE id = $1`, id) })

	return id
}

func (f *endpointFixture) assertDisabledTomorrow(t *testing.T, db *sql.DB) {
	t.Helper()

	rows := versionRows(t, db, f.priced)
	require.Len(t, rows, 2, "a disabled version is appended")
	assert.False(t, rows[1].enabled)
	assert.Equal(t, 2, rows[1].version, "numbered like any other version")
	assert.Equal(t, dbToday(t, db, 1), rows[1].effectiveFrom, "from tomorrow, so today's usage stays priced")
	assert.False(t, rows[1].createdBy.Valid, "created by the system")
	assert.True(t, resolvedEnabled(t, db, f.priced, 0), "today keeps its price")
	assert.False(t, resolvedEnabled(t, db, f.priced, 1), "tomorrow is unpriced")

	assert.Len(t, versionRows(t, db, f.stopped), 2, "an already disabled target gets nothing more")
	assert.Empty(t, versionRows(t, db, f.empty), "a target with no version gets none")
	assert.Len(t, versionRows(t, db, f.otherEndpoint), 1, "another endpoint is untouched")
	assert.Len(t, versionRows(t, db, f.otherType), 1, "the other endpoint type is untouched")
	assert.Len(t, versionRows(t, db, f.otherWorkspace), 1, "another workspace is untouched")
}

func TestBillingDisablesPriceOnEndpointDelete(t *testing.T) {
	db := GetTestDB(t)

	t.Run("soft delete then hard delete appends once", func(t *testing.T) {
		f := newEndpointFixture(t, db, "endpoint")
		id := insertServedModelsEndpoint(t, db, "ep-a", f.ws, `{"served_models":["m-priced"]}`, false)

		_, err := db.Exec(`UPDATE api.endpoints SET metadata.deletion_timestamp = now() WHERE id = $1`, id)
		require.NoError(t, err)
		f.assertDisabledTomorrow(t, db)

		_, err = db.Exec(`DELETE FROM api.endpoints WHERE id = $1`, id)
		require.NoError(t, err)
		f.assertDisabledTomorrow(t, db)
	})

	t.Run("a hard delete alone appends once", func(t *testing.T) {
		f := newEndpointFixture(t, db, "endpoint")
		id := insertServedModelsEndpoint(t, db, "ep-a", f.ws, `{"served_models":["m-priced"]}`, false)

		_, err := db.Exec(`DELETE FROM api.endpoints WHERE id = $1`, id)
		require.NoError(t, err)
		f.assertDisabledTomorrow(t, db)
	})

	t.Run("an update that does not delete appends nothing", func(t *testing.T) {
		f := newEndpointFixture(t, db, "endpoint")
		id := insertServedModelsEndpoint(t, db, "ep-a", f.ws, `{"served_models":["m-priced"]}`, false)

		_, err := db.Exec(`UPDATE api.endpoints SET metadata.display_name = 'renamed' WHERE id = $1`, id)
		require.NoError(t, err)
		assert.Len(t, versionRows(t, db, f.priced), 1)
	})

	t.Run("an external endpoint is handled the same way", func(t *testing.T) {
		f := newEndpointFixture(t, db, "external-endpoint")
		id := insertExternalEndpoint(t, db, "ep-a", f.ws)

		_, err := db.Exec(`UPDATE api.external_endpoints SET metadata.deletion_timestamp = now() WHERE id = $1`, id)
		require.NoError(t, err)
		f.assertDisabledTomorrow(t, db)

		_, err = db.Exec(`DELETE FROM api.external_endpoints WHERE id = $1`, id)
		require.NoError(t, err)
		f.assertDisabledTomorrow(t, db)
	})

	t.Run("versions dated after tomorrow are disabled on their own days", func(t *testing.T) {
		cases := []struct {
			name   string
			future []int // days from today of later prices
		}{
			{"one later date", []int{5}},
			{"two later dates", []int{5, 9}},
			{"a later price on tomorrow", []int{1, 5}},
		}

		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				f := newEndpointFixture(t, db, "endpoint")
				id := insertServedModelsEndpoint(t, db, "ep-a", f.ws, `{"served_models":["m-priced"]}`, false)

				for _, d := range c.future {
					p := unified("3")
					p.effectiveFrom = dbToday(t, db, d)
					_, _, err := addPrice(t, db, f.manager, f.priced, p)
					require.NoError(t, err)
				}
				// The stopped target gets a later price too, so it needs one disabled version.
				p := unified("3")
				p.effectiveFrom = dbToday(t, db, 7)
				_, _, err := addPrice(t, db, f.manager, f.stopped, p)
				require.NoError(t, err)

				_, err = db.Exec(`UPDATE api.endpoints SET metadata.deletion_timestamp = now() WHERE id = $1`, id)
				require.NoError(t, err)

				wantDays := map[string]bool{dbToday(t, db, 1): true}
				for _, d := range c.future {
					wantDays[dbToday(t, db, d)] = true
				}

				rows := versionRows(t, db, f.priced)
				appended := rows[1+len(c.future):]
				require.Len(t, appended, len(wantDays), "one disabled version per day from tomorrow on")
				for _, r := range appended {
					assert.False(t, r.enabled)
					assert.False(t, r.createdBy.Valid, "created by the system")
					assert.True(t, wantDays[r.effectiveFrom], "unexpected day %s", r.effectiveFrom)
					delete(wantDays, r.effectiveFrom)
				}

				stopped := versionRows(t, db, f.stopped)
				require.Len(t, stopped, 4, "only the later price day of the stopped target is disabled")
				assert.False(t, stopped[3].enabled)
				assert.Equal(t, dbToday(t, db, 7), stopped[3].effectiveFrom)

				assert.True(t, resolvedEnabled(t, db, f.priced, 0), "today keeps its price")
				for d := 1; d <= 12; d++ {
					assert.False(t, resolvedEnabled(t, db, f.priced, d), "day +%d is unpriced", d)
					assert.False(t, resolvedEnabled(t, db, f.stopped, d), "stopped target day +%d is unpriced", d)
				}

				before := len(versionRows(t, db, f.priced))
				_, err = db.Exec(`DELETE FROM api.endpoints WHERE id = $1`, id)
				require.NoError(t, err)
				assert.Len(t, versionRows(t, db, f.priced), before, "the hard delete appends nothing")
				assert.Len(t, versionRows(t, db, f.stopped), 4, "the hard delete appends nothing")
			})
		}
	})

	t.Run("a recreated endpoint keeps today's price and is unpriced from tomorrow", func(t *testing.T) {
		f := newEndpointFixture(t, db, "endpoint")
		id := insertServedModelsEndpoint(t, db, "ep-a", f.ws, `{"served_models":["m-priced"]}`, false)

		_, err := db.Exec(`DELETE FROM api.endpoints WHERE id = $1`, id)
		require.NoError(t, err)

		before := versionRows(t, db, f.priced)[0]

		insertServedModelsEndpoint(t, db, "ep-a", f.ws, `{"served_models":["m-priced"]}`, false)

		targets, err := listTargets(t, db, f.manager, f.ws)
		require.NoError(t, err)
		assert.Equal(t, "priced", targets["endpoint/ep-a/m-priced"].status, "usage on the day of deletion is still priced")

		// Let tomorrow come: move the system version to today.
		require.NoError(t, execWithContext(t, db, nil, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`SET LOCAL session_replication_role = replica`); err != nil {
				return err
			}

			_, err := tx.Exec(`UPDATE api.billing_price_versions SET effective_from = api.billing_today()
				WHERE workspace = $1 AND endpoint_name = 'ep-a' AND model = 'm-priced' AND version = 2`, f.ws)

			return err
		}))

		targets, err = listTargets(t, db, f.manager, f.ws)
		require.NoError(t, err)
		got := targets["endpoint/ep-a/m-priced"]
		assert.True(t, got.endpointExists)
		assert.Equal(t, "unpriced", got.status, "the new endpoint must be priced again")

		after := versionRows(t, db, f.priced)[0]
		assert.Equal(t, before, after, "the price in force before the deletion is unchanged")
	})
}

// resolvedEnabled applies the price resolution rule to the day offsetDays
// from today: the latest effective_from on or before it, then the highest
// version. No version counts as unpriced.
func resolvedEnabled(t *testing.T, db *sql.DB, tg billingTarget, offsetDays int) bool {
	t.Helper()

	var enabled bool
	err := db.QueryRow(`
		SELECT enabled FROM api.billing_price_versions
		WHERE workspace = $1 AND endpoint_type = $2 AND endpoint_name = $3 AND model = $4
		  AND effective_from <= date_trunc('day', now())::date + $5::int
		ORDER BY effective_from DESC, version DESC
		LIMIT 1`, tg.ws, tg.typ, tg.name, tg.model, offsetDays).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}

	require.NoError(t, err)

	return enabled
}
