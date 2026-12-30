package dbtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
)

func TestInterruptedStreamUsageLedgerAndSettlement(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()
	waitForPostgREST(t)

	user := CreateTestUser(t, "streamledgeruser", "streamledger@example.com", "testpassword")

	var keyID string
	err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT id FROM api.create_api_key(
				p_workspace := 'stream-ledger-ws',
				p_name := 'stream-ledger-key',
				p_quota := 1000000
			)`).Scan(&keyID)
	})
	if err != nil {
		t.Fatalf("failed to create API key: %v", err)
	}

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_usage_records WHERE api_key_id = $1", keyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_daily_usage WHERE (spec).api_key_id = $1", keyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.group_daily_usage WHERE api_key_id = $1", keyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", keyID)
	})

	rpc := func(path, body string) map[string]interface{} {
		t.Helper()
		status, raw := postgrestRequest(t, http.MethodPost, path, body)
		if status != http.StatusOK {
			t.Fatalf("POST %s got status %d: %s", path, status, raw)
		}
		var res map[string]interface{}
		if err := json.Unmarshal([]byte(raw), &res); err != nil {
			t.Fatalf("decode %s response %q: %v", path, raw, err)
		}
		return res
	}

	dailyTotal := func() int64 {
		t.Helper()
		var total sql.NullInt64
		if err := db.QueryRowContext(ctx,
			"SELECT SUM((spec).total_usage) FROM api.api_daily_usage WHERE (spec).api_key_id = $1", keyID).Scan(&total); err != nil {
			t.Fatalf("read api_daily_usage: %v", err)
		}
		return total.Int64
	}

	groupStats := func() (int64, int64) {
		t.Helper()
		var reqs, tokens sql.NullInt64
		if err := db.QueryRowContext(ctx,
			"SELECT SUM(requests), SUM(total_tokens) FROM api.group_daily_usage WHERE api_key_id = $1", keyID).Scan(&reqs, &tokens); err != nil {
			t.Fatalf("read group_daily_usage: %v", err)
		}
		return reqs.Int64, tokens.Int64
	}

	t.Run("unsettled row is skipped by aggregation and retained until settled", func(t *testing.T) {
		reqID := "stream-unsettled-" + keyID
		res := rpc("/rpc/record_api_usage", fmt.Sprintf(`{
			"p_api_key_id":%q,"p_request_id":%q,"p_usage_amount":null,
			"p_endpoint_name":"ep1","p_endpoint_type":"endpoint","p_model_name":"qwen",
			"p_usage_source":"unsettled","p_stream_state":"downstream_interrupted",
			"p_message_id":"gen-1","p_provider_request_id":"prov-1"
		}`, keyID, reqID))
		if res["success"] != true || res["usage_source"] != "unsettled" {
			t.Fatalf("unexpected unsettled insert response: %v", res)
		}

		// Aggregation must skip unsettled NULL rows without NULL-poisoning or trigger failure.
		if _, err := db.ExecContext(ctx, "SELECT api.aggregate_usage_records(now() + interval '1 minute')"); err != nil {
			t.Fatalf("aggregate_usage_records failed with unsettled row present: %v", err)
		}
		if got := dailyTotal(); got != 0 {
			t.Fatalf("dailyTotal=%d want 0 for unsettled row", got)
		}

		// 15m cleanup must retain unsettled rows.
		if _, err := db.ExecContext(ctx, "SELECT api.cleanup_aggregated_records('0 seconds'::interval, 1000)"); err != nil {
			t.Fatalf("cleanup_aggregated_records failed: %v", err)
		}
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM api.api_usage_records WHERE request_id = $1 AND is_aggregated = false", reqID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("unsettled row missing after normal cleanup: count=%d err=%v", count, err)
		}

		// Settle the unsettled row asynchronously, then aggregate once.
		settle := rpc("/rpc/settle_api_usage", fmt.Sprintf(`{
			"p_request_id":%q,"p_usage_amount":420,"p_prompt_tokens":300,"p_completion_tokens":120
		}`, reqID))
		if settle["success"] != true || settle["settled"] != true {
			t.Fatalf("unexpected settle response: %v", settle)
		}

		// Duplicate settlement before aggregation is idempotent.
		dupSettle := rpc("/rpc/settle_api_usage", fmt.Sprintf(`{"p_request_id":%q,"p_usage_amount":999}`, reqID))
		if dupSettle["settled"] != false || dupSettle["reason"] != "already_settled" {
			t.Fatalf("expected already_settled, got %v", dupSettle)
		}

		if _, err := db.ExecContext(ctx, "SELECT api.aggregate_usage_records(now() + interval '1 minute')"); err != nil {
			t.Fatalf("aggregate after settlement failed: %v", err)
		}
		if got := dailyTotal(); got != 420 {
			t.Fatalf("dailyTotal=%d want 420", got)
		}
		if reqs, tokens := groupStats(); reqs != 1 || tokens != 420 {
			t.Fatalf("groupStats=(%d, %d) want (1, 420)", reqs, tokens)
		}

		// Settlement after aggregation refuses to mutate daily aggregates.
		afterAgg := rpc("/rpc/settle_api_usage", fmt.Sprintf(`{"p_request_id":%q,"p_usage_amount":500}`, reqID))
		if afterAgg["settled"] != false || afterAgg["reason"] != "already_aggregated" {
			t.Fatalf("expected already_aggregated, got %v", afterAgg)
		}
	})

	t.Run("provider_partial aggregates known lower bound immediately and supports pre-aggregation upgrade", func(t *testing.T) {
		partialAggID := "stream-partial-agg-" + keyID
		res := rpc("/rpc/record_api_usage", fmt.Sprintf(`{
			"p_api_key_id":%q,"p_request_id":%q,"p_usage_amount":5000,
			"p_endpoint_name":"ep1","p_endpoint_type":"endpoint","p_model_name":"claude",
			"p_prompt_tokens":5000,"p_completion_tokens":null,"p_cache_read_tokens":2000,
			"p_usage_source":"provider_partial","p_stream_state":"downstream_interrupted"
		}`, keyID, partialAggID))
		if res["success"] != true {
			t.Fatalf("partial insert failed: %v", res)
		}

		if _, err := db.ExecContext(ctx, "SELECT api.aggregate_usage_records(now() + interval '1 minute')"); err != nil {
			t.Fatalf("aggregate partial failed: %v", err)
		}
		if got := dailyTotal(); got != 5420 {
			t.Fatalf("dailyTotal=%d want 5420 (420 + 5000)", got)
		}

		// Un-aggregated provider_partial upgrades cleanly to provider_final before cron runs.
		partialUpgradeID := "stream-partial-upgrade-" + keyID
		_ = rpc("/rpc/record_api_usage", fmt.Sprintf(`{
			"p_api_key_id":%q,"p_request_id":%q,"p_usage_amount":1000,
			"p_endpoint_name":"ep1","p_endpoint_type":"endpoint","p_model_name":"claude",
			"p_prompt_tokens":1000,"p_usage_source":"provider_partial"
		}`, keyID, partialUpgradeID))
		up := rpc("/rpc/settle_api_usage", fmt.Sprintf(`{
			"p_request_id":%q,"p_usage_amount":1350,"p_prompt_tokens":1000,"p_completion_tokens":350
		}`, partialUpgradeID))
		if up["settled"] != true {
			t.Fatalf("pre-aggregation partial upgrade failed: %v", up)
		}
		if _, err := db.ExecContext(ctx, "SELECT api.aggregate_usage_records(now() + interval '1 minute')"); err != nil {
			t.Fatalf("aggregate upgraded partial failed: %v", err)
		}
		if reqs, tokens := groupStats(); reqs != 3 || tokens != 6770 {
			t.Fatalf("groupStats=(%d, %d) want (3, 6770)", reqs, tokens)
		}
	})

	t.Run("non-service roles cannot call record_api_usage or settle_api_usage over PostgREST", func(t *testing.T) {
		userToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"role": "api_user",
			"sub":  user.ID,
			"exp":  time.Now().Add(time.Hour).Unix(),
		}).SignedString([]byte(TestJWTSecret))
		if err != nil {
			t.Fatalf("sign user token: %v", err)
		}
		for _, tc := range []struct {
			token string
			path  string
			body  string
		}{
			{"", "/rpc/settle_api_usage", `{"p_request_id":"x","p_usage_amount":10}`},
			{userToken, "/rpc/settle_api_usage", `{"p_request_id":"x","p_usage_amount":10}`},
			{userToken, "/rpc/record_api_usage", fmt.Sprintf(`{"p_api_key_id":%q,"p_request_id":"forged","p_usage_amount":1}`, keyID)},
		} {
			code, raw := postgrestAs(t, tc.token, http.MethodPost, tc.path, tc.body)
			if code != http.StatusUnauthorized && code != http.StatusForbidden {
				t.Fatalf("expected 401/403 for non-service token on %s, got %d %s", tc.path, code, raw)
			}
		}
	})
}
