package dbtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// seedDetailedUsage writes the single api_daily_usage row a key gets for one day
// (api_daily_usage_key_date_idx is unique on key+date), carrying every
// "<endpoint_type>|<endpoint_name>|<model>" dimension in its
// detailed_dimensional_usage -- the shape sync_api_key_usage accumulates.
// total_usage is their sum, as the
// real aggregation keeps the two in step.
//
// endpoint_type here MUST be the ledger's own spelling -- "endpoint" /
// "external-endpoint" -- because vector derives it from the request path
// (deploy/docker/neutree-core/vector/vector.yml:24), NOT the gateway's
// "internal" / "external" that allowed_models entries use. Seeding these rows
// with the gateway spelling would make the tests agree with a matcher that
// never matches anything in production.
func seedDetailedUsage(t *testing.T, db *sql.DB, name, workspace, apiKeyID string, byDimension map[string]int) {
	t.Helper()

	detail := map[string]map[string]int{}
	total := 0

	for k, v := range byDimension {
		detail[k] = map[string]int{"total": v, "prompt": v, "completion": 0}
		total += v
	}

	encoded, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("encode detailed usage: %v", err)
	}

	if _, err := db.Exec(`
		INSERT INTO api.api_daily_usage (api_version, kind, metadata, spec, status)
		VALUES ('v1','ApiDailyUsage',
			ROW($1, NULL, $2, NULL, now(), now(), '{}'::json, '{}'::json)::api.metadata,
			ROW($3::uuid, CURRENT_DATE, $4, '{}'::jsonb, $5::jsonb)::api.api_daily_usage_spec,
			ROW(now())::api.api_daily_usage_status)`,
		name, workspace, apiKeyID, total, string(encoded)); err != nil {
		t.Fatalf("insert detailed daily usage: %v", err)
	}
}

// TestApiKeyPerModelQuota covers per-model token quotas: the limit hangs off an
// allowed_models entry, and as soon as any entry carries one the key's overall
// token_quota stops being enforced. Usage is read from the ledger's
// detailed_dimensional_usage, keyed by the same (type, endpoint, model) triple the
// allowlist entries are scoped to.
func TestApiKeyPerModelQuota(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	user := CreateTestUser(t, "pmquotauser", "pmquota@example.com", "testpassword")

	// paid-model is capped per (external, ep-ext); free-model has no limit at all.
	// The overall token_quota is deliberately present and tiny: it must be ignored
	// entirely while any entry carries a limit.
	const limits = `{
		"token_quota": {"limit": 1, "period": "monthly"},
		"allowed_models": [
			{"model": "free-model"},
			{"model": "paid-model", "type": "external", "endpoint_name": "ep-ext", "token_limit": 1000}
		]
	}`

	var apiKeyID string
	err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT id FROM api.create_api_key(
				p_workspace := 'pmquota-ws',
				p_name := 'pmquota-key',
				p_quota := 0,
				p_limits := $1::jsonb
			)`, limits).Scan(&apiKeyID)
	})
	if err != nil {
		t.Fatalf("create_api_key with per-model limits: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_daily_usage WHERE (spec).api_key_id = $1", apiKeyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", apiKeyID)
	})

	// 300 tokens on the capped entry, plus usage on dimensions that must NOT count
	// against it: the same model on a different endpoint, and a different model.
	seedDetailedUsage(t, db, "pmquota-u1", "pmquota-ws", apiKeyID, map[string]int{
		"external-endpoint|ep-ext|paid-model":   300,
		"external-endpoint|ep-other|paid-model": 700,
		"endpoint|ep-int|free-model":            900,
	})

	remaining := func(t *testing.T, model, epType, epName interface{}) sql.NullInt64 {
		t.Helper()

		var rem sql.NullInt64
		err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx,
				`SELECT api.get_api_key_remaining($1, $2, $3, $4)`, apiKeyID, model, epType, epName).Scan(&rem)
		})
		if err != nil {
			t.Fatalf("get_api_key_remaining: %v", err)
		}

		return rem
	}

	t.Run("pinned entry counts only its own dimension", func(t *testing.T) {
		// 1000 - 300. The 700 on ep-other and the 900 on free-model are other
		// dimensions and must not be charged here.
		if got := remaining(t, "paid-model", "external", "ep-ext"); !got.Valid || got.Int64 != 700 {
			t.Fatalf("expected remaining 700, got %v", got)
		}
	})

	t.Run("a model with no entry limit is unlimited", func(t *testing.T) {
		if got := remaining(t, "free-model", "internal", "ep-int"); got.Valid {
			t.Fatalf("expected NULL (unlimited) for an unlimited entry, got %v", got.Int64)
		}
	})

	t.Run("the pinned entry does not match a different endpoint", func(t *testing.T) {
		// The entry pins endpoint_name=ep-ext, so a request that hit ep-other
		// matches no limited entry: unlimited here, enforced by the access plugin
		// elsewhere if the model is not permitted at all.
		if got := remaining(t, "paid-model", "external", "ep-other"); got.Valid {
			t.Fatalf("expected NULL for a non-matching endpoint, got %v", got.Int64)
		}
	})

	t.Run("overall token_quota is not enforced while an entry carries a limit", func(t *testing.T) {
		// token_quota.limit is 1 and total usage is 1900; had the overall quota
		// still applied, every one of these would be deeply negative.
		if got := remaining(t, "free-model", "internal", "ep-int"); got.Valid {
			t.Fatalf("overall quota leaked into per-model mode: got %v", got.Int64)
		}
	})

	t.Run("no model on the call is unlimited (fail-open for an old gateway)", func(t *testing.T) {
		var rem sql.NullInt64
		err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT api.get_api_key_remaining($1)`, apiKeyID).Scan(&rem)
		})
		if err != nil {
			t.Fatalf("get_api_key_remaining (legacy 1-arg call): %v", err)
		}
		if rem.Valid {
			t.Fatalf("expected NULL when no model is supplied, got %v", rem.Int64)
		}
	})

	t.Run("get_api_key_limits reports when the window resets", func(t *testing.T) {
		// Computed server-side: CURRENT_DATE is the database's date, and a
		// browser a timezone away would disagree by a day right at a boundary.
		var period, start, resets string
		if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `
				SELECT j ->> 'quota_period', j ->> 'quota_period_start', j ->> 'quota_resets_at'
				FROM (SELECT api.get_api_key_limits($1) AS j) s`, apiKeyID).
				Scan(&period, &start, &resets)
		}); err != nil {
			t.Fatalf("get_api_key_limits: %v", err)
		}

		var wantStart string
		var atBoundary bool
		if err := db.QueryRowContext(ctx, `
			SELECT api.api_key_period_start($1)::text,
			       $2::timestamptz = api.api_key_period_reset($1)`,
			period, resets).Scan(&wantStart, &atBoundary); err != nil {
			t.Fatalf("period helpers: %v", err)
		}

		if start != wantStart || !atBoundary {
			t.Fatalf("expected start %s and the next period boundary, got %s..%s", wantStart, start, resets)
		}

		// A timestamp with an offset, so a client can show it in its own zone.
		if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T00:00:00[+-]\d{2}:\d{2}$`).MatchString(resets) {
			t.Fatalf("quota_resets_at %q is not a midnight timestamp with an offset", resets)
		}
	})

	t.Run("api_key_period_reset is the next period start at midnight of the session time zone", func(t *testing.T) {
		for _, period := range []string{"daily", "weekly", "monthly", "yearly"} {
			var ok bool
			var got string
			err := execWithContext(t, db, nil, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `SET LOCAL TIME ZONE 'Asia/Shanghai'`); err != nil {
					return err
				}
				return tx.QueryRowContext(ctx, `
					SELECT api.api_key_period_reset($1) = (CASE $1
					           WHEN 'daily'   THEN CURRENT_DATE + 1
					           WHEN 'weekly'  THEN (date_trunc('week',  CURRENT_DATE) + interval '1 week')::date
					           WHEN 'monthly' THEN (date_trunc('month', CURRENT_DATE) + interval '1 month')::date
					           ELSE (date_trunc('year', CURRENT_DATE) + interval '1 year')::date
					       END)::timestamp AT TIME ZONE 'Asia/Shanghai',
					       to_jsonb(api.api_key_period_reset($1)) #>> '{}'`, period).Scan(&ok, &got)
			})
			if err != nil {
				t.Fatalf("%s: %v", period, err)
			}
			if !ok || !strings.HasSuffix(got, "T00:00:00+08:00") {
				t.Errorf("%s: got %s, want the next period start at 00:00+08:00", period, got)
			}
		}
	})

	t.Run("get_api_key_limits reports per-entry used/remaining and granularity", func(t *testing.T) {
		var granularity, used, rem string
		var freeUsed sql.NullString
		err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `
				SELECT j ->> 'quota_granularity',
				       j #>> '{allowed_models,1,used}',
				       j #>> '{allowed_models,1,remaining}',
				       j #>> '{allowed_models,0,used}'
				FROM (SELECT api.get_api_key_limits($1) AS j) s`, apiKeyID).
				Scan(&granularity, &used, &rem, &freeUsed)
		})
		if err != nil {
			t.Fatalf("get_api_key_limits: %v", err)
		}
		if granularity != "per_model" {
			t.Fatalf("expected quota_granularity=per_model, got %s", granularity)
		}
		if used != "300" || rem != "700" {
			t.Fatalf("expected used=300 remaining=700, got used=%s remaining=%s", used, rem)
		}
		// An entry without a limit gets no used/remaining: there is nothing to
		// count against, and reporting a number would imply a cap.
		if freeUsed.Valid {
			t.Fatalf("expected no used on an unlimited entry, got %s", freeUsed.String)
		}
	})

	t.Run("clearing every entry limit falls back to the overall quota", func(t *testing.T) {
		const next = `{
			"token_quota": {"limit": 5000, "period": "monthly"},
			"allowed_models": [
				{"model": "free-model"},
				{"model": "paid-model", "type": "external", "endpoint_name": "ep-ext"}
			]
		}`
		if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, `SELECT api.set_api_key_limits($1, $2::jsonb)`, apiKeyID, next)
			return e
		}); err != nil {
			t.Fatalf("set_api_key_limits: %v", err)
		}
		// Back to one pool: 5000 - (300 + 700 + 900).
		if got := remaining(t, "paid-model", "external", "ep-ext"); !got.Valid || got.Int64 != 3100 {
			t.Fatalf("expected remaining 3100 after falling back to the overall quota, got %v", got)
		}

		var granularity string
		if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx,
				`SELECT api.get_api_key_limits($1) ->> 'quota_granularity'`, apiKeyID).Scan(&granularity)
		}); err != nil {
			t.Fatalf("get_api_key_limits after fallback: %v", err)
		}
		if granularity != "overall" {
			t.Fatalf("expected quota_granularity=overall after clearing entry limits, got %s", granularity)
		}
	})
}

// TestApiKeyPerModelQuotaWildcard covers an entry that pins neither type nor
// endpoint_name: its usage is the sum of every detail key for that model, not a
// single lookup.
func TestApiKeyPerModelQuotaWildcard(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	user := CreateTestUser(t, "pmwilduser", "pmwild@example.com", "testpassword")

	const limits = `{"allowed_models":[{"model":"shared-model","token_limit":1000}]}`

	var apiKeyID string
	if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT id FROM api.create_api_key(
				p_workspace := 'pmwild-ws',
				p_name := 'pmwild-key',
				p_quota := 0,
				p_limits := $1::jsonb
			)`, limits).Scan(&apiKeyID)
	}); err != nil {
		t.Fatalf("create_api_key: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_daily_usage WHERE (spec).api_key_id = $1", apiKeyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", apiKeyID)
	})

	seedDetailedUsage(t, db, "pmwild-u1", "pmwild-ws", apiKeyID, map[string]int{
		// Same model reached through two different endpoints, one internal and one
		// external: an unpinned entry caps their sum.
		"endpoint|ep-a|shared-model":          100,
		"external-endpoint|ep-b|shared-model": 250,
		// A different model must not be charged against it.
		"endpoint|ep-a|another-model": 900,
	})

	var rem sql.NullInt64
	if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT api.get_api_key_remaining($1, 'shared-model', 'internal', 'ep-a')`, apiKeyID).Scan(&rem)
	}); err != nil {
		t.Fatalf("get_api_key_remaining: %v", err)
	}
	// 1000 - (100 + 250); the 900 on another-model is not counted.
	if !rem.Valid || rem.Int64 != 650 {
		t.Fatalf("expected remaining 650, got %v", rem)
	}
}

// TestApiKeyPerModelQuotaValidation covers validate_api_key_limits' two new rules:
// token_limit is two-state (absent = unlimited, present = positive integer), and
// entries of a model that carries a limit must not overlap.
func TestApiKeyPerModelQuotaValidation(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	user := CreateTestUser(t, "pmvaliduser", "pmvalid@example.com", "testpassword")

	create := func(t *testing.T, limits string) (string, error) {
		t.Helper()

		var id string
		err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `
				SELECT id FROM api.create_api_key(
					p_workspace := 'pmvalid-ws',
					p_name := 'pmvalid-key',
					p_quota := 0,
					p_limits := $1::jsonb
				)`, limits).Scan(&id)
		})
		if err == nil {
			_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", id)
		}

		return id, err
	}

	t.Run("rejects a non-positive or fractional token_limit", func(t *testing.T) {
		for _, bad := range []string{
			`{"allowed_models":[{"model":"m","token_limit":0}]}`,
			`{"allowed_models":[{"model":"m","token_limit":-1}]}`,
			`{"allowed_models":[{"model":"m","token_limit":1.5}]}`,
			`{"allowed_models":[{"model":"m","token_limit":"100"}]}`,
		} {
			if _, err := create(t, bad); err == nil {
				t.Fatalf("expected rejection of %s", bad)
			}
		}
	})

	t.Run("rejects a token_limit outside the bigint range", func(t *testing.T) {
		// get_api_key_remaining reads token_limit back with ::bigint. A larger
		// number passing validation would make that RPC raise, and the quota
		// plugin reads a failed lookup as "unknown" and fails open -- so an
		// out-of-range limit would silently mean no limit at all.
		for _, bad := range []string{
			`{"allowed_models":[{"model":"m","token_limit":9223372036854775808}]}`,
			`{"allowed_models":[{"model":"m","token_limit":1e30}]}`,
			`{"token_quota":{"limit":9223372036854775808,"period":"monthly"}}`,
		} {
			if _, err := create(t, bad); err == nil {
				t.Fatalf("expected rejection of %s", bad)
			}
		}
	})

	t.Run("reads a JSON null allowed_models without erroring", func(t *testing.T) {
		// Validation accepts a JSON null allowlist as "unset". COALESCE does not
		// replace a JSON null -- it is not an SQL NULL -- so a reader that fed
		// it straight to jsonb_array_elements raised "cannot extract elements
		// from a scalar", which the gateway sees as a failed lookup and fails
		// open on.
		var id string
		var remaining sql.NullInt64
		err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, `
				SELECT id FROM api.create_api_key(
					p_workspace := 'pmvalid-ws',
					p_name := 'pmvalid-null-allowlist',
					p_quota := 0,
					p_limits := '{"allowed_models":null,"token_quota":{"limit":100,"period":"monthly"}}'::jsonb
				)`).Scan(&id); err != nil {
				return err
			}
			return tx.QueryRowContext(ctx,
				"SELECT api.get_api_key_remaining($1::uuid)", id).Scan(&remaining)
		})
		t.Cleanup(func() {
			if id != "" {
				_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", id)
			}
		})
		if err != nil {
			t.Fatalf("get_api_key_remaining on a null allowlist: %v", err)
		}
		if !remaining.Valid || remaining.Int64 != 100 {
			t.Fatalf("expected the overall quota to still apply, got %v", remaining)
		}
	})

	t.Run("accepts a period-only token_quota and uses that period", func(t *testing.T) {
		// A per-model key has a period but no overall amount, and the period is
		// stored on token_quota. The UI therefore writes { period } with no
		// limit; without this shape the period could not be persisted at all and
		// every per-model key silently fell back to monthly.
		var id string
		var period string
		var remaining sql.NullInt64
		err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, `
				SELECT id FROM api.create_api_key(
					p_workspace := 'pmvalid-ws',
					p_name := 'pmvalid-period-only',
					p_quota := 0,
					p_limits := '{"token_quota":{"period":"weekly"},
					              "allowed_models":[{"model":"m","token_limit":500}]}'::jsonb
				)`).Scan(&id); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx,
				"SELECT api.get_api_key_limits($1::uuid) ->> 'quota_period'", id).Scan(&period); err != nil {
				return err
			}
			// No overall amount means the overall quota stays unenforced.
			return tx.QueryRowContext(ctx,
				"SELECT api.get_api_key_remaining($1::uuid)", id).Scan(&remaining)
		})
		t.Cleanup(func() {
			if id != "" {
				_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", id)
			}
		})
		if err != nil {
			t.Fatalf("period-only token_quota: %v", err)
		}
		if period != "weekly" {
			t.Fatalf("expected the stored period to be used, got %q", period)
		}
		if remaining.Valid {
			t.Fatalf("expected no overall quota, got %v", remaining.Int64)
		}
	})

	t.Run("rejects overlapping entries for a limited model", func(t *testing.T) {
		for _, bad := range []string{
			// A bare entry is a wildcard, so it overlaps the pinned one.
			`{"allowed_models":[{"model":"m","token_limit":100},{"model":"m","type":"external"}]}`,
			// Pinning only `type` on both still leaves endpoint_name wildcard on both.
			`{"allowed_models":[{"model":"m","type":"external","token_limit":100},{"model":"m","type":"external","endpoint_name":"ep"}]}`,
			// Exact duplicates overlap too.
			`{"allowed_models":[{"model":"m","type":"external","endpoint_name":"ep","token_limit":100},{"model":"m","type":"external","endpoint_name":"ep"}]}`,
		} {
			if _, err := create(t, bad); err == nil {
				t.Fatalf("expected rejection of overlapping entries: %s", bad)
			}
		}
	})

	t.Run("accepts disjoint entries for a limited model", func(t *testing.T) {
		for _, ok := range []string{
			// Different endpoints of the same model, both pinned: a partition.
			`{"allowed_models":[{"model":"m","type":"external","endpoint_name":"ep-a","token_limit":100},{"model":"m","type":"external","endpoint_name":"ep-b","token_limit":200}]}`,
			// Different IE/EE sides of the same model name -- the case per-model
			// quotas exist for.
			`{"allowed_models":[{"model":"m","type":"internal"},{"model":"m","type":"external","token_limit":200}]}`,
			// Overlap across DIFFERENT models is not overlap.
			`{"allowed_models":[{"model":"m","token_limit":100},{"model":"n"},{"model":"n","type":"external"}]}`,
		} {
			if _, err := create(t, ok); err != nil {
				t.Fatalf("expected %s to be accepted, got %v", ok, err)
			}
		}
	})

	t.Run("leaves overlapping entries alone when no entry is limited", func(t *testing.T) {
		// The allowed_models endpoint-scope migration moved legacy name-only
		// entries into this shape, so overlap must
		// stay legal for keys that carry no per-model quota; otherwise existing keys
		// would start failing on their next edit.
		const legacy = `{"allowed_models":[{"model":"m"},{"model":"m","type":"external"},{"model":"m","type":"external","endpoint_name":"ep"}]}`
		if _, err := create(t, legacy); err != nil {
			t.Fatalf("expected legacy overlapping allowlist to remain valid, got %v", err)
		}
	})
}

// TestApiKeyPerModelQuotaEndpointTypeVocabulary pins the translation between the
// vocabulary allowed_models entries are written in ("internal" / "external", what
// the gateway stashes and the access plugin matches on) and the one the usage
// ledger stores ("endpoint" / "external-endpoint", which vector derives from the
// request path). They are different spellings of the same distinction; without
// the translation a per-model quota matches no usage at all and silently never
// enforces.
func TestApiKeyPerModelQuotaEndpointTypeVocabulary(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	user := CreateTestUser(t, "pmvocabuser", "pmvocab@example.com", "testpassword")

	// Same model name on both sides, each capped separately -- the case per-model
	// quotas exist for, and the one that breaks if the spellings are compared raw.
	const limits = `{"allowed_models":[
		{"model":"dual","type":"internal","token_limit":1000},
		{"model":"dual","type":"external","token_limit":500}
	]}`

	var apiKeyID string
	if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT id FROM api.create_api_key(
				p_workspace := 'pmvocab-ws',
				p_name := 'pmvocab-key',
				p_quota := 0,
				p_limits := $1::jsonb
			)`, limits).Scan(&apiKeyID)
	}); err != nil {
		t.Fatalf("create_api_key: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_daily_usage WHERE (spec).api_key_id = $1", apiKeyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", apiKeyID)
	})

	seedDetailedUsage(t, db, "pmvocab-u1", "pmvocab-ws", apiKeyID, map[string]int{
		"endpoint|ep-in|dual":           400,
		"external-endpoint|ep-out|dual": 120,
	})

	remaining := func(t *testing.T, epType string) sql.NullInt64 {
		t.Helper()

		var rem sql.NullInt64
		if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx,
				`SELECT api.get_api_key_remaining($1, 'dual', $2, NULL)`, apiKeyID, epType).Scan(&rem)
		}); err != nil {
			t.Fatalf("get_api_key_remaining(%s): %v", epType, err)
		}

		return rem
	}

	// "internal" must read the ledger's "endpoint|..." rows: 1000 - 400.
	if got := remaining(t, "internal"); !got.Valid || got.Int64 != 600 {
		t.Fatalf("internal: expected remaining 600, got %v", got)
	}
	// "external" must read "external-endpoint|..." rows: 500 - 120. If the
	// spellings were compared raw this would be the untouched 500.
	if got := remaining(t, "external"); !got.Valid || got.Int64 != 380 {
		t.Fatalf("external: expected remaining 380, got %v", got)
	}
}

// TestApiKeysUsageSummaryTopModel covers what the list page reads for a
// per-model key: the most utilised limited model, which is the only single
// figure a list can honestly show when models have different limits and some
// have none at all.
func TestApiKeysUsageSummaryTopModel(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	user := CreateTestUser(t, "topmodeluser", "topmodel@example.com", "testpassword")

	// deep is the busiest in absolute tokens; glm is the busiest as a RATIO,
	// which is what "needs attention" means. free has no limit at all and must
	// not compete, even though it burns the most.
	const limits = `{"allowed_models":[
		{"model":"free",  "type":"external", "endpoint_name":"ep-free"},
		{"model":"deep",  "type":"external", "endpoint_name":"ep-deep", "token_limit":1000},
		{"model":"glm",   "type":"external", "endpoint_name":"ep-glm",  "token_limit":100}
	]}`

	var apiKeyID string
	if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT id FROM api.create_api_key(
				p_workspace := 'topmodel-ws',
				p_name := 'topmodel-key',
				p_quota := 0,
				p_limits := $1::jsonb
			)`, limits).Scan(&apiKeyID)
	}); err != nil {
		t.Fatalf("create_api_key: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_daily_usage WHERE (spec).api_key_id = $1", apiKeyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", apiKeyID)
	})

	seedDetailedUsage(t, db, "topmodel-u1", "topmodel-ws", apiKeyID, map[string]int{
		"external-endpoint|ep-free|free": 5000, // unlimited: biggest, no denominator
		"external-endpoint|ep-deep|deep": 400,  // 40% of 1000
		"external-endpoint|ep-glm|glm":   90,   // 90% of 100  <- the answer
	})

	type row struct {
		granularity  string
		used         int64
		topModel     sql.NullString
		topUsed      sql.NullInt64
		topLimit     sql.NullInt64
		limitedCount int
	}

	read := func(t *testing.T, ids any) row {
		t.Helper()

		var r row
		if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `
				SELECT granularity, used, top_model, top_model_used, top_model_limit, limited_models
				FROM api.get_api_keys_usage_summary($1, $2)
				WHERE api_key_id = $3`, "topmodel-ws", ids, apiKeyID).
				Scan(&r.granularity, &r.used, &r.topModel, &r.topUsed, &r.topLimit, &r.limitedCount)
		}); err != nil {
			t.Fatalf("get_api_keys_usage_summary: %v", err)
		}

		return r
	}

	t.Run("names the most utilised limited model, not the busiest one", func(t *testing.T) {
		r := read(t, nil)

		if r.granularity != "per_model" {
			t.Fatalf("expected per_model, got %s", r.granularity)
		}
		// glm at 90% beats deep at 40%, even though deep burned 4x more tokens.
		if !r.topModel.Valid || r.topModel.String != "glm" {
			t.Fatalf("expected top model glm, got %v", r.topModel)
		}
		if r.topUsed.Int64 != 90 || r.topLimit.Int64 != 100 {
			t.Fatalf("expected glm 90/100, got %v/%v", r.topUsed, r.topLimit)
		}
		// The unlimited model is excluded from the count: it has no ratio.
		if r.limitedCount != 2 {
			t.Fatalf("expected 2 limited models, got %d", r.limitedCount)
		}
		// ...but its usage still counts toward the key total.
		if r.used != 5490 {
			t.Fatalf("expected total 5490, got %d", r.used)
		}
	})

	t.Run("scoping by api key id returns the same figures", func(t *testing.T) {
		// The id list only bounds the work; it must not change any answer.
		full := read(t, nil)
		scoped := read(t, "{"+apiKeyID+"}")

		if scoped != full {
			t.Fatalf("scoped read differs from full read:\n  full=%+v\n  scoped=%+v", full, scoped)
		}
	})

	t.Run("an over-limit model sorts first", func(t *testing.T) {
		// Ratios above 1 are exactly what a list should surface.
		if _, err := db.ExecContext(ctx, `
			UPDATE api.api_daily_usage
			SET spec.detailed_dimensional_usage =
				'{"external-endpoint|ep-deep|deep":{"total":2000,"prompt":0,"completion":0},
				  "external-endpoint|ep-glm|glm":{"total":90,"prompt":0,"completion":0}}'::jsonb
			WHERE (spec).api_key_id = $1`, apiKeyID); err != nil {
			t.Fatalf("update usage: %v", err)
		}

		// deep is now 200% against glm's 90%.
		if r := read(t, nil); !r.topModel.Valid || r.topModel.String != "deep" {
			t.Fatalf("expected the over-limit model to win, got %v", r.topModel)
		}
	})
}

// TestApiKeysUsageSummaryPerEndpointEntries pins that two entries for one model
// which differ only by endpoint stay two entries in the summary. The per-entry
// grouping originally omitted endpoint_name, so two such entries sharing a
// token_limit collapsed into a single row whose "used" was the sum of both --
// reporting a model at twice its real utilisation and undercounting how many
// limited models the key has.
func TestApiKeysUsageSummaryPerEndpointEntries(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	user := CreateTestUser(t, "perepuser", "perep@example.com", "testpassword")

	// Same model, same type, SAME limit -- the shape that collapsed.
	const limits = `{"allowed_models":[
		{"model":"dual", "type":"external", "endpoint_name":"ep-a", "token_limit":1000},
		{"model":"dual", "type":"external", "endpoint_name":"ep-b", "token_limit":1000}
	]}`

	var apiKeyID string
	if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT id FROM api.create_api_key(
				p_workspace := 'perep-ws',
				p_name := 'perep-key',
				p_quota := 0,
				p_limits := $1::jsonb
			)`, limits).Scan(&apiKeyID)
	}); err != nil {
		t.Fatalf("create_api_key: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_daily_usage WHERE (spec).api_key_id = $1", apiKeyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", apiKeyID)
	})

	seedDetailedUsage(t, db, "perep-u1", "perep-ws", apiKeyID, map[string]int{
		"external-endpoint|ep-a|dual": 300,
		"external-endpoint|ep-b|dual": 200,
	})

	var topModel sql.NullString
	var topUsed, topLimit sql.NullInt64
	var limitedCount int
	if err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT top_model, top_model_used, top_model_limit, limited_models
			FROM api.get_api_keys_usage_summary($1, NULL)
			WHERE api_key_id = $2`, "perep-ws", apiKeyID).
			Scan(&topModel, &topUsed, &topLimit, &limitedCount)
	}); err != nil {
		t.Fatalf("get_api_keys_usage_summary: %v", err)
	}

	// Two distinct limited entries, not one merged entry.
	if limitedCount != 2 {
		t.Fatalf("expected 2 limited entries, got %d", limitedCount)
	}
	// The busier endpoint wins at 300/1000 -- not 500/1000, which is what the
	// merged row reported.
	if !topModel.Valid || topModel.String != "dual" {
		t.Fatalf("expected top model dual, got %v", topModel)
	}
	if topUsed.Int64 != 300 || topLimit.Int64 != 1000 {
		t.Fatalf("expected dual 300/1000, got %v/%v", topUsed, topLimit)
	}
}
