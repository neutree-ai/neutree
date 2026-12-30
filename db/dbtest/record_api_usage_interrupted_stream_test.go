package dbtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

func TestInterruptedStreamUsageLedger(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()
	waitForPostgREST(t)
	user := CreateTestUser(t, "streamledgeruser", "streamledger@example.com", "testpassword")

	var keyID string
	err := execWithContext(t, db, []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT id FROM api.create_api_key(
			p_workspace := 'stream-ledger-ws', p_name := 'stream-ledger-key', p_quota := 1000000)`).Scan(&keyID)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_usage_records WHERE api_key_id = $1", keyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_daily_usage WHERE (spec).api_key_id = $1", keyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.group_daily_usage WHERE api_key_id = $1", keyID)
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", keyID)
	})

	rpc := func(body string) map[string]any {
		t.Helper()
		status, raw := postgrestRequest(t, http.MethodPost, "/rpc/record_api_usage", body)
		if status != http.StatusOK {
			t.Fatalf("record_api_usage status=%d body=%s", status, raw)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	base := func(id, amount, source string) string {
		return fmt.Sprintf(`{"p_api_key_id":%q,"p_request_id":%q,"p_usage_amount":%s,"p_endpoint_name":"ep","p_endpoint_type":"endpoint","p_model_name":"model","p_usage_source":%q}`, keyID, id, amount, source)
	}

	if got := rpc(base("final", "7", "provider_final")); got["success"] != true {
		t.Fatalf("final: %v", got)
	}
	if got := rpc(base("partial", "5000", "provider_partial")); got["success"] != true {
		t.Fatalf("partial: %v", got)
	}
	if got := rpc(fmt.Sprintf(`{"p_api_key_id":%q,"p_request_id":"unsettled","p_usage_amount":null,"p_usage_source":"unsettled","p_stream_state":"downstream_interrupted"}`, keyID)); got["success"] != true {
		t.Fatalf("unsettled: %v", got)
	}

	if _, err := db.ExecContext(ctx, "SELECT api.aggregate_usage_records(now() + interval '1 minute')"); err != nil {
		t.Fatal(err)
	}
	var total int64
	if err := db.QueryRowContext(ctx, "SELECT (spec).total_usage FROM api.api_daily_usage WHERE (spec).api_key_id = $1", keyID).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 5007 {
		t.Fatalf("daily total=%d, want 5007", total)
	}
	var unsettled int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM api.api_usage_records WHERE request_id='unsettled' AND usage_amount IS NULL AND is_aggregated=false").Scan(&unsettled); err != nil {
		t.Fatal(err)
	}
	if unsettled != 1 {
		t.Fatalf("unsettled rows=%d, want 1", unsettled)
	}
}
