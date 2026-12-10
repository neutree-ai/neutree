package dbtest

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedLedgerDaysAgo records usage of tg on each of the given days before today.
func seedLedgerDaysAgo(t *testing.T, db *sql.DB, tg billingTarget, daysAgo ...int) {
	t.Helper()

	for _, d := range daysAgo {
		_, err := db.Exec(`
			INSERT INTO api.group_daily_usage (usage_date, workspace, endpoint_type, endpoint_name, model_name, requests, total_tokens)
			VALUES (CURRENT_DATE - $5::int, $1, $2, $3, $4, 1, 10)`, tg.ws, tg.typ, tg.name, tg.model, d)
		require.NoError(t, err)
	}
}

func pricedFrom(price, day string) billingPrice {
	p := unified(price)
	p.effectiveFrom = day

	return p
}

func TestBillingFirstPriceMayStartInThePast(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")

	t.Run("the first price may start on the first day of usage", func(t *testing.T) {
		tg := billingTarget{ws, "endpoint", "ep-first", "m"}
		seedLedgerDaysAgo(t, db, tg, 10, 3, 0)
		require.NoError(t, setMetering(t, db, manager, tg, true))

		targets, err := listTargets(t, db, manager, ws)
		require.NoError(t, err)
		got := targets["endpoint/ep-first/m"]
		assert.False(t, got.hasVersions)
		assert.Equal(t, dbToday(t, db, -10), got.firstUsageDate.String)

		_, _, err = addPrice(t, db, manager, tg, pricedFrom("1", dbToday(t, db, -11)))
		requireBillingErr(t, "a first price before the first day of usage", err, "10359")

		version, from, err := addPrice(t, db, manager, tg, pricedFrom("1", dbToday(t, db, -10)))
		require.NoError(t, err)
		assert.Equal(t, int64(1), version)
		assert.Equal(t, dbToday(t, db, -10), from, "the date is kept, not moved to today")

		targets, err = listTargets(t, db, manager, ws)
		require.NoError(t, err)
		got = targets["endpoint/ep-first/m"]
		assert.True(t, got.hasVersions)
		assert.Equal(t, "priced", got.status)
		assert.Equal(t, dbToday(t, db, -10), got.effectiveFrom.String)

		t.Run("a later version may not start in the past", func(t *testing.T) {
			_, _, err := addPrice(t, db, manager, tg, pricedFrom("2", dbToday(t, db, -1)))
			requireBillingErr(t, "a second version dated yesterday", err, "10359")

			_, _, err = addPrice(t, db, manager, tg, pricedFrom("2", dbToday(t, db, -10)))
			requireBillingErr(t, "a second version on the first day of usage", err, "10359")

			version, from, err := addPrice(t, db, manager, tg, pricedFrom("2", dbToday(t, db, 0)))
			require.NoError(t, err)
			assert.Equal(t, int64(2), version)
			assert.Equal(t, dbToday(t, db, 0), from)

			assert.Len(t, versionRows(t, db, tg), 2, "the refused saves stored nothing")
		})
	})

	t.Run("a first price somewhere in the usage period is accepted", func(t *testing.T) {
		tg := billingTarget{ws, "endpoint", "ep-mid", "m"}
		seedLedgerDaysAgo(t, db, tg, 10)
		require.NoError(t, setMetering(t, db, manager, tg, true))

		_, from, err := addPrice(t, db, manager, tg, pricedFrom("1", dbToday(t, db, -4)))
		require.NoError(t, err)
		assert.Equal(t, dbToday(t, db, -4), from)
	})

	t.Run("a target without usage starts today at the earliest", func(t *testing.T) {
		tg := billingTarget{ws, "external-endpoint", "ext-new", "m"}
		require.NoError(t, setMetering(t, db, manager, tg, true))

		_, _, err := addPrice(t, db, manager, tg, pricedFrom("1", dbToday(t, db, -1)))
		requireBillingErr(t, "a first price before today with no usage", err, "10359")

		_, from, err := addPrice(t, db, manager, tg, pricedFrom("1", dbToday(t, db, 0)))
		require.NoError(t, err)
		assert.Equal(t, dbToday(t, db, 0), from)
	})

	t.Run("usage of another target does not lower the bound", func(t *testing.T) {
		tg := billingTarget{ws, "endpoint", "ep-other", "m"}
		seedLedgerDaysAgo(t, db, billingTarget{ws, "endpoint", "ep-other", "other-model"}, 5)
		seedLedgerDaysAgo(t, db, billingTarget{ws, "external-endpoint", "ep-other", "m"}, 5)
		require.NoError(t, setMetering(t, db, manager, tg, true))

		_, _, err := addPrice(t, db, manager, tg, pricedFrom("1", dbToday(t, db, -5)))
		requireBillingErr(t, "a first price backed by another target's usage", err, "10359")
	})

	t.Run("a disabled version may not start in the past", func(t *testing.T) {
		tg := billingTarget{ws, "endpoint", "ep-off", "m"}
		seedLedgerDaysAgo(t, db, tg, 10)
		require.NoError(t, setMetering(t, db, manager, tg, true))

		off := disabled()
		off.effectiveFrom = dbToday(t, db, -5)
		_, _, err := addPrice(t, db, manager, tg, off)
		requireBillingErr(t, "a disabled first version in the past", err, "10359")

		_, _, err = addPrice(t, db, manager, tg, pricedFrom("1", dbToday(t, db, -10)))
		require.NoError(t, err)

		_, _, err = addPrice(t, db, manager, tg, off)
		requireBillingErr(t, "a disabled later version in the past", err, "10359")

		_, from, err := addPrice(t, db, manager, tg, disabled())
		require.NoError(t, err)
		assert.Equal(t, dbToday(t, db, 0), from)
	})

	t.Run("a target whose only version is disabled has no first price left", func(t *testing.T) {
		tg := billingTarget{ws, "endpoint", "ep-off-first", "m"}
		seedLedgerDaysAgo(t, db, tg, 10)
		require.NoError(t, setMetering(t, db, manager, tg, true))

		_, _, err := addPrice(t, db, manager, tg, disabled())
		require.NoError(t, err)

		_, _, err = addPrice(t, db, manager, tg, pricedFrom("1", dbToday(t, db, -10)))
		requireBillingErr(t, "a price after a disabled version, dated in the past", err, "10359")
	})
}

// Two first prices saved at once: the second waits on the switch lock the
// first holds, then sees the first's version, so it may not start in the past.
func TestBillingFirstPriceConcurrent(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")
	tg := billingTarget{ws, "endpoint", "ep-race-first", "m"}
	seedLedgerDaysAgo(t, db, tg, 7)
	require.NoError(t, setMetering(t, db, manager, tg, true))
	day := dbToday(t, db, -7)

	first, err := db.Begin()
	require.NoError(t, err)

	defer func() { _ = first.Rollback() }()

	for _, set := range []SetContextFunc{setUserContext(manager), setJwtSecretContext()} {
		require.NoError(t, set(first))
	}

	_, err = first.Exec(`SELECT api.add_price_version($1, $2, $3, $4, $5::date, 'CNY', 'unified', 1)`,
		tg.ws, tg.typ, tg.name, tg.model, day)
	require.NoError(t, err)

	second := make(chan error, 1)

	go func() {
		_, _, err := addPrice(t, db, manager, tg, pricedFrom("2", day))
		second <- err
	}()

	// Commit only once the second save waits on the lock, so they overlap.
	require.Eventually(t, func() bool {
		var waiting int
		_ = db.QueryRow(`SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%add_price_version%'`).Scan(&waiting)

		return waiting == 1
	}, 10*time.Second, 20*time.Millisecond, "the second save must wait for the first")

	require.NoError(t, first.Commit())
	requireBillingErr(t, "the second of two concurrent first saves", <-second, "10359")

	rows := versionRows(t, db, tg)
	require.Len(t, rows, 1)
	assert.Equal(t, 1, rows[0].version)
	assert.Equal(t, day, rows[0].effectiveFrom)
}

// The endpoint-delete trigger appends its disabled version as before when the
// price in force started in the past.
func TestBillingFirstPriceThenEndpointDelete(t *testing.T) {
	db := GetTestDB(t)
	ws := createBillingWorkspace(t, db)
	manager := billingUser(t, db, "billing:manage")
	tg := billingTarget{ws, "endpoint", "ep-del", "m"}
	seedLedgerDaysAgo(t, db, tg, 6)
	require.NoError(t, setMetering(t, db, manager, tg, true))

	id := insertServedModelsEndpoint(t, db, "ep-del", ws, `{"served_models":["m"]}`, false)

	_, _, err := addPrice(t, db, manager, tg, pricedFrom("1", dbToday(t, db, -6)))
	require.NoError(t, err)

	_, err = db.Exec(`DELETE FROM api.endpoints WHERE id = $1`, id)
	require.NoError(t, err)

	rows := versionRows(t, db, tg)
	require.Len(t, rows, 2)
	assert.Equal(t, dbToday(t, db, -6), rows[0].effectiveFrom, "the first price keeps its date")
	assert.False(t, rows[1].enabled)
	assert.Equal(t, dbToday(t, db, 1), rows[1].effectiveFrom, "disabled from tomorrow")
	assert.False(t, rows[1].createdBy.Valid, "created by the system")
}
