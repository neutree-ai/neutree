package dbtest

import (
	"context"
	"database/sql"
	"testing"
)

// TestApiKeyUpdateRPCsDoNotReturnSecret checks that the RPCs that change an
// existing key return the row without status.sk_value. The key is shown only
// when it is created.
func TestApiKeyUpdateRPCsDoNotReturnSecret(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	user := CreateTestUser(t, "secretrpcuser", "secretrpc@example.com", "testpassword")
	asUser := []SetContextFunc{setUserContext(user.ID), setJwtSecretContext()}

	var apiKeyID string

	var created sql.NullString

	err := execWithContext(t, db, asUser, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT id, (status).sk_value FROM api.create_api_key(
				p_workspace := 'secret-rpc-ws',
				p_name := 'secret-rpc-key',
				p_quota := 0
			)`).Scan(&apiKeyID, &created)
	})
	if err != nil {
		t.Fatalf("create_api_key: %v", err)
	}

	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, "DELETE FROM api.api_keys WHERE id = $1", apiKeyID)
	})

	if !created.Valid || created.String == "" {
		t.Fatalf("create_api_key must return the new key")
	}

	tests := []struct {
		name  string
		query string
	}{
		{
			name:  "set_api_key_limits",
			query: `SELECT id, (status).sk_value, (status).phase FROM api.set_api_key_limits($1, '{"rpm": 10}'::jsonb)`,
		},
		{
			name: "update_api_key_configuration",
			query: `SELECT id, (status).sk_value, (status).phase
				FROM api.update_api_key_configuration($1, NULL, '{"rpm": 20}'::jsonb, 'renamed', '')`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var id string

			var secret, phase sql.NullString

			err := execWithContext(t, db, asUser, func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, tt.query, apiKeyID).Scan(&id, &secret, &phase)
			})
			if err != nil {
				t.Fatalf("%s: %v", tt.name, err)
			}

			if id != apiKeyID {
				t.Fatalf("returned id %s, want %s", id, apiKeyID)
			}

			if secret.Valid {
				t.Fatalf("%s returned status.sk_value", tt.name)
			}

			if !phase.Valid {
				t.Fatalf("%s dropped the rest of status", tt.name)
			}

			var stored sql.NullString
			if err := db.QueryRowContext(ctx,
				`SELECT (status).sk_value FROM api.api_keys WHERE id = $1`, apiKeyID).Scan(&stored); err != nil {
				t.Fatalf("read stored key: %v", err)
			}

			if stored.String != created.String {
				t.Fatalf("%s changed the stored key", tt.name)
			}
		})
	}
}
