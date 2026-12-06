package dbtest

import (
	"database/sql"
	"encoding/json"
	"testing"
)

const quotaResetWorkspace = "quota-reset-ws"

// createKeyWithLimits creates a personal key of userID with the given limits.
func createKeyWithLimits(t *testing.T, db *sql.DB, userID, limits string) string {
	t.Helper()

	var id string

	if err := commitAs(t, db, userID, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT id FROM api.create_api_key(
				p_workspace := $1, p_name := $2, p_quota := 0, p_limits := $3::jsonb)`,
			quotaResetWorkspace, newOrgName("quota-reset"), limits).Scan(&id)
	}); err != nil {
		t.Fatalf("create_api_key: %v", err)
	}

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.api_daily_usage WHERE (spec).api_key_id = $1`, id)
		_, _ = db.Exec(`DELETE FROM api.api_keys WHERE id = $1`, id)
	})

	return id
}

// setDayUsage replaces the key's api_daily_usage row of the given day, as the
// aggregation does when it adds the latest records to the day.
func setDayUsage(t *testing.T, db *sql.DB, keyID, day string, byDimension map[string]int) {
	t.Helper()

	detail := map[string]map[string]int{}
	total := 0

	for k, v := range byDimension {
		detail[k] = map[string]int{"total": v, "prompt": v, "completion": 0}
		total += v
	}

	encoded, err := json.Marshal(detail)
	if err != nil {
		t.Fatal(err)
	}

	mustExec(t, db, `DELETE FROM api.api_daily_usage WHERE (spec).api_key_id = $1 AND (spec).usage_date = $2::date`, keyID, day)
	mustExec(t, db, `
		INSERT INTO api.api_daily_usage (api_version, kind, metadata, spec, status)
		VALUES ('v1','ApiDailyUsage',
			ROW($1, NULL, $2, NULL, now(), now(), '{}'::json, '{}'::json)::api.metadata,
			ROW($3::uuid, $4::date, $5, '{}'::jsonb, $6::jsonb)::api.api_daily_usage_spec,
			ROW(now())::api.api_daily_usage_status)`,
		newOrgName("quota-reset-usage"), quotaResetWorkspace, keyID, day, total, string(encoded))
}

func resetQuotaAs(t *testing.T, db *sql.DB, userID, keyID string, model any) (int, error) {
	t.Helper()

	var n int

	err := commitAs(t, db, userID, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT count(*) FROM api.reset_api_key_quota($1, $2)`, keyID, model).Scan(&n)
	})

	return n, err
}

func mustResetQuota(t *testing.T, db *sql.DB, userID, keyID string, model any) {
	t.Helper()

	if _, err := resetQuotaAs(t, db, userID, keyID, model); err != nil {
		t.Fatalf("reset_api_key_quota(%v): %v", model, err)
	}
}

// remainingOf reads what the quota plugin reads, with its service_role token.
func remainingOf(t *testing.T, db *sql.DB, keyID string, model, epType, epName any) sql.NullInt64 {
	t.Helper()

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	mustTxExec(t, tx, `SELECT set_config('request.jwt.claims', '{"role":"service_role"}', true)`)

	var rem sql.NullInt64
	if err := tx.QueryRow(`SELECT api.get_api_key_remaining($1, $2, $3, $4)`, keyID, model, epType, epName).Scan(&rem); err != nil {
		t.Fatalf("get_api_key_remaining: %v", err)
	}

	return rem
}

func wantRemaining(t *testing.T, got sql.NullInt64, want int64) {
	t.Helper()

	if !got.Valid || got.Int64 != want {
		t.Fatalf("remaining = %v, want %d", got, want)
	}
}

// limitsAs returns get_api_key_limits as the owner, the figures the UI shows.
func limitsAs(t *testing.T, db *sql.DB, userID, keyID string) map[string]any {
	t.Helper()

	var raw []byte
	if err := asUser(t, db, userID, nil, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT api.get_api_key_limits($1)`, keyID).Scan(&raw)
	}); err != nil {
		t.Fatalf("get_api_key_limits: %v", err)
	}

	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}

	return out
}

// summaryUsedAs returns used and top_model_used from get_api_keys_usage_summary.
func summaryUsedAs(t *testing.T, db *sql.DB, userID, keyID string) (int64, sql.NullInt64) {
	t.Helper()

	var (
		used    int64
		topUsed sql.NullInt64
	)

	if err := asUser(t, db, userID, nil, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT used, top_model_used FROM api.get_api_keys_usage_summary($1, ARRAY[$2::uuid])`,
			quotaResetWorkspace, keyID).Scan(&used, &topUsed)
	}); err != nil {
		t.Fatalf("get_api_keys_usage_summary: %v", err)
	}

	return used, topUsed
}

func ledgerTotal(t *testing.T, db *sql.DB, keyID string) (int, int64) {
	t.Helper()

	var (
		rows  int
		total int64
	)

	if err := db.QueryRow(`SELECT count(*), COALESCE(SUM((spec).total_usage), 0) FROM api.api_daily_usage WHERE (spec).api_key_id = $1`, keyID).
		Scan(&rows, &total); err != nil {
		t.Fatal(err)
	}

	return rows, total
}

func TestResetApiKeyQuota_WholeKey(t *testing.T) {
	db := GetTestDB(t)
	owner := rawUser(t, db, "qr-owner")
	other := rawUser(t, db, "qr-other")

	key := createKeyWithLimits(t, db, owner, `{"token_quota": {"limit": 1000, "period": "monthly"}}`)
	today := "now"
	setDayUsage(t, db, key, today, map[string]int{"endpoint|ep|m1": 1200})

	// The previous period never counts, with or without a reset.
	mustExec(t, db, `
		INSERT INTO api.api_daily_usage (api_version, kind, metadata, spec, status)
		VALUES ('v1','ApiDailyUsage',
			ROW($1, NULL, $2, NULL, now(), now(), '{}'::json, '{}'::json)::api.metadata,
			ROW($3::uuid, (api.api_key_period_start('monthly') - 1), 5000, '{}'::jsonb, '{}'::jsonb)::api.api_daily_usage_spec,
			ROW(now())::api.api_daily_usage_status)`,
		newOrgName("quota-reset-old"), quotaResetWorkspace, key)

	wantRemaining(t, remainingOf(t, db, key, nil, nil, nil), -200)
	rowsBefore, totalBefore := ledgerTotal(t, db, key)

	t.Run("another user is refused", func(t *testing.T) {
		_, err := resetQuotaAs(t, db, other, key, nil)
		wantErr(t, "another user resetting", err, "not found or permission denied")
		wantRemaining(t, remainingOf(t, db, key, nil, nil, nil), -200)
	})

	t.Run("the owner resets the key to its full quota", func(t *testing.T) {
		n, err := resetQuotaAs(t, db, owner, key, nil)
		if err != nil || n != 1 {
			t.Fatalf("owner resetting: n=%d err=%v", n, err)
		}

		wantRemaining(t, remainingOf(t, db, key, nil, nil, nil), 1000)

		tq := limitsAs(t, db, owner, key)["token_quota"].(map[string]any)
		if tq["used"].(float64) != 0 || tq["remaining"].(float64) != 1000 {
			t.Fatalf("get_api_key_limits token_quota = %v, want used 0 remaining 1000", tq)
		}

		if used, _ := summaryUsedAs(t, db, owner, key); used != 0 {
			t.Fatalf("summary used = %d, want 0", used)
		}
	})

	t.Run("usage records are kept", func(t *testing.T) {
		rows, total := ledgerTotal(t, db, key)
		if rows != rowsBefore || total != totalBefore {
			t.Fatalf("ledger %d rows / %d tokens, was %d / %d", rows, total, rowsBefore, totalBefore)
		}
	})

	t.Run("usage after the reset counts again", func(t *testing.T) {
		setDayUsage(t, db, key, today, map[string]int{"endpoint|ep|m1": 1500})
		wantRemaining(t, remainingOf(t, db, key, nil, nil, nil), 700)

		if used, _ := summaryUsedAs(t, db, owner, key); used != 300 {
			t.Fatalf("summary used = %d, want 300", used)
		}
	})

	t.Run("a second reset takes the usage at that moment", func(t *testing.T) {
		mustResetQuota(t, db, owner, key, nil)
		wantRemaining(t, remainingOf(t, db, key, nil, nil, nil), 1000)
	})

	t.Run("the reset rows record actor, period and baseline", func(t *testing.T) {
		var (
			n        int
			baseline int64
			actor    string
			period   string
		)

		if err := asUser(t, db, owner, nil, func(tx *sql.Tx) error {
			return tx.QueryRow(`
				SELECT count(*) OVER (), baseline, actor, period FROM api.api_key_quota_resets
				WHERE api_key_id = $1 ORDER BY id DESC LIMIT 1`, key).Scan(&n, &baseline, &actor, &period)
		}); err != nil {
			t.Fatal(err)
		}

		if n != 2 || baseline != 1500 || actor != owner || period != "monthly" {
			t.Fatalf("latest of %d rows: baseline %d actor %s period %s", n, baseline, actor, period)
		}

		if got := countAs(t, db, other, nil, `SELECT count(*) FROM api.api_key_quota_resets WHERE api_key_id = $1`, key); got != 0 {
			t.Fatalf("another user sees %d reset rows of the key", got)
		}
	})

	t.Run("rows cannot be written directly", func(t *testing.T) {
		_, err := execAs(t, db, owner, `
			INSERT INTO api.api_key_quota_resets (api_key_id, period, period_start, baseline)
			VALUES ($1, 'monthly', api.api_key_period_start('monthly'), 999999)`, key)
		wantErr(t, "owner inserting a reset row", err, "row-level security")

		n, err := execAs(t, db, owner, `UPDATE api.api_key_quota_resets SET baseline = 999999 WHERE api_key_id = $1`, key)
		if err != nil || n != 0 {
			t.Fatalf("owner updating reset rows: n=%d err=%v", n, err)
		}
	})

	t.Run("a baseline of another period does not count", func(t *testing.T) {
		mustExec(t, db, `DELETE FROM api.api_key_quota_resets WHERE api_key_id = $1`, key)
		mustExec(t, db, `
			INSERT INTO api.api_key_quota_resets (api_key_id, period, period_start, baseline)
			VALUES ($1, 'monthly', (api.api_key_period_start('monthly') - interval '1 month')::date, 1500)`, key)
		wantRemaining(t, remainingOf(t, db, key, nil, nil, nil), -500)
	})
}

func TestResetApiKeyQuota_PerModel(t *testing.T) {
	db := GetTestDB(t)
	owner := rawUser(t, db, "qr-pm-owner")

	// paid-model has two limited entries (external on ep-ext, any internal);
	// cheap-model one; free-model none.
	key := createKeyWithLimits(t, db, owner, `{
		"token_quota": {"limit": 1, "period": "monthly"},
		"allowed_models": [
			{"model": "free-model"},
			{"model": "paid-model", "type": "external", "endpoint_name": "ep-ext", "token_limit": 1000},
			{"model": "paid-model", "type": "internal", "token_limit": 500},
			{"model": "cheap-model", "token_limit": 100}
		]
	}`)
	setDayUsage(t, db, key, "now", map[string]int{
		"external-endpoint|ep-ext|paid-model": 900,
		"endpoint|ep-int|paid-model":          400,
		"endpoint|ep-int|cheap-model":         80,
		"endpoint|ep-int|free-model":          5000,
	})

	wantRemaining(t, remainingOf(t, db, key, "paid-model", "external", "ep-ext"), 100)
	wantRemaining(t, remainingOf(t, db, key, "paid-model", "internal", "ep-int"), 100)
	wantRemaining(t, remainingOf(t, db, key, "cheap-model", "internal", "ep-int"), 20)

	t.Run("a model without a token limit is refused", func(t *testing.T) {
		for _, m := range []string{"free-model", "no-such-model"} {
			_, err := resetQuotaAs(t, db, owner, key, m)
			wantErr(t, "resetting "+m, err, "10337")
		}
	})

	t.Run("resetting a model resets each of its entries and nothing else", func(t *testing.T) {
		n, err := resetQuotaAs(t, db, owner, key, "paid-model")
		if err != nil || n != 2 {
			t.Fatalf("resetting paid-model: n=%d err=%v", n, err)
		}

		wantRemaining(t, remainingOf(t, db, key, "paid-model", "external", "ep-ext"), 1000)
		wantRemaining(t, remainingOf(t, db, key, "paid-model", "internal", "ep-int"), 500)
		wantRemaining(t, remainingOf(t, db, key, "cheap-model", "internal", "ep-int"), 20)

		for _, e := range limitsAs(t, db, owner, key)["allowed_models"].([]any) {
			entry := e.(map[string]any)
			if entry["model"] == "paid-model" && entry["used"].(float64) != 0 {
				t.Fatalf("get_api_key_limits entry %v, want used 0", entry)
			}

			if entry["model"] == "cheap-model" && entry["used"].(float64) != 80 {
				t.Fatalf("get_api_key_limits entry %v, want used 80", entry)
			}
		}

		// The summary's top entry is now cheap-model at 80%.
		used, top := summaryUsedAs(t, db, owner, key)
		if used != 6380 || !top.Valid || top.Int64 != 80 {
			t.Fatalf("summary used %d top_model_used %v, want 6380 and 80", used, top)
		}
	})

	t.Run("usage after the reset counts against the model", func(t *testing.T) {
		setDayUsage(t, db, key, "now", map[string]int{
			"external-endpoint|ep-ext|paid-model": 950,
			"endpoint|ep-int|paid-model":          400,
			"endpoint|ep-int|cheap-model":         80,
			"endpoint|ep-int|free-model":          5000,
		})
		wantRemaining(t, remainingOf(t, db, key, "paid-model", "external", "ep-ext"), 950)
		wantRemaining(t, remainingOf(t, db, key, "paid-model", "internal", "ep-int"), 500)
	})

	t.Run("a whole-key reset resets every limited entry", func(t *testing.T) {
		n, err := resetQuotaAs(t, db, owner, key, nil)
		if err != nil || n != 3 {
			t.Fatalf("whole-key reset: n=%d err=%v", n, err)
		}

		wantRemaining(t, remainingOf(t, db, key, "paid-model", "external", "ep-ext"), 1000)
		wantRemaining(t, remainingOf(t, db, key, "paid-model", "internal", "ep-int"), 500)
		wantRemaining(t, remainingOf(t, db, key, "cheap-model", "internal", "ep-int"), 100)
	})
}

func TestResetApiKeyQuota_Refusals(t *testing.T) {
	db := GetTestDB(t)
	owner := rawUser(t, db, "qr-refuse")

	t.Run("a key without a token quota", func(t *testing.T) {
		key := createKeyWithLimits(t, db, owner, `{"rpm": 10}`)
		_, err := resetQuotaAs(t, db, owner, key, nil)
		wantErr(t, "whole-key reset without quota", err, "10338")
	})

	t.Run("a model on a key with an overall quota only", func(t *testing.T) {
		key := createKeyWithLimits(t, db, owner, `{"token_quota": {"limit": 10, "period": "daily"}, "allowed_models": [{"model": "m"}]}`)
		_, err := resetQuotaAs(t, db, owner, key, "m")
		wantErr(t, "model reset without a model limit", err, "10337")
	})
}

func TestResetApiKeyQuota_ServiceAccountKey(t *testing.T) {
	f := newSAFixture(t)
	sa := f.mustSA(t)
	key := f.mustSAKey(t, sa, map[string]any{"token_quota": map[string]any{"limit": 100, "period": "weekly"}})
	setDayUsage(t, f.db, key, "now", map[string]int{"endpoint|ep|m": 150})

	for _, tc := range []struct {
		name  string
		actor string
	}{
		{"a member of the Team", f.member},
		{"another user", f.nobody},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			_, err := resetQuotaAs(t, f.db, tc.actor, key, nil)
			wantErr(t, tc.name, err, "not found or permission denied")
		})
	}

	wantRemaining(t, remainingOf(t, f.db, key, nil, nil, nil), -50)

	t.Run("team-admin resets", func(t *testing.T) {
		mustResetQuota(t, f.db, f.admin, key, nil)
		wantRemaining(t, remainingOf(t, f.db, key, nil, nil, nil), 100)
	})
}
