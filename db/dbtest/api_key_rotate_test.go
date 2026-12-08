package dbtest

import (
	"database/sql"
	"testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// createUserKey creates a personal key of userID as userID and returns its id
// and value.
func createUserKey(t *testing.T, db *sql.DB, userID string, expiresIn any) (string, string) {
	t.Helper()

	var id, value string

	if err := commitAs(t, db, userID, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT id, (status).sk_value FROM api.create_api_key(
				p_workspace := 'rotate-ws', p_name := $1, p_quota := 0, p_expires_in := $2::integer)`,
			newOrgName("rotate-key"), expiresIn).Scan(&id, &value)
	}); err != nil {
		t.Fatalf("create_api_key: %v", err)
	}

	return id, value
}

func rotateAs(t *testing.T, db *sql.DB, userID, keyID string) (string, error) {
	t.Helper()

	var value string

	err := commitAs(t, db, userID, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT api.rotate_api_key($1)`, keyID).Scan(&value)
	})

	return value, err
}

func storedKeyValue(t *testing.T, db *sql.DB, keyID string) string {
	t.Helper()

	var value string
	if err := db.QueryRow(`SELECT (status).sk_value FROM api.api_keys WHERE id = $1`, keyID).Scan(&value); err != nil {
		t.Fatalf("read stored value: %v", err)
	}

	return value
}

// payloadOf decrypts a key value the way api.rotate_api_key does and returns
// the payload length and its trailing expires_at.
func payloadOf(t *testing.T, db *sql.DB, value string) (int, int64) {
	t.Helper()

	var (
		n         int
		expiresAt int64
	)

	if err := db.QueryRow(`
		WITH raw AS (
			SELECT decode(translate(substr($1, 4), '-_', '+/')
			              || repeat('=', (4 - length(substr($1, 4)) % 4) % 4), 'base64') AS b
		), plain AS (
			SELECT public.decrypt(substring(b FROM 1 FOR length(b) - 16), $2::bytea, 'aes') AS p FROM raw
		)
		SELECT length(p), ('x' || encode(substring(p FROM length(p) - 7 FOR 8), 'hex'))::bit(64)::bigint
		FROM plain`, value, testJwtSecret).Scan(&n, &expiresAt); err != nil {
		t.Fatalf("decode %s: %v", value, err)
	}

	return n, expiresAt
}

func TestRotateApiKey_Owner(t *testing.T) {
	db := GetTestDB(t)
	owner := rawUser(t, db, "rotate-owner")
	other := rawUser(t, db, "rotate-other")

	keyID, created := createUserKey(t, db, owner, 3600)

	var name, limitsBefore string
	if err := db.QueryRow(`SELECT (metadata).name, COALESCE((spec).limits::text, '') FROM api.api_keys WHERE id = $1`, keyID).
		Scan(&name, &limitsBefore); err != nil {
		t.Fatal(err)
	}

	t.Run("another user is refused", func(t *testing.T) {
		_, err := rotateAs(t, db, other, keyID)
		wantErr(t, "another user rotating", err, "not found or permission denied")

		if got := storedKeyValue(t, db, keyID); got != created {
			t.Fatalf("a refused rotation changed the stored value")
		}
	})

	first, err := rotateAs(t, db, owner, keyID)
	if err != nil {
		t.Fatalf("owner rotating: %v", err)
	}

	second, err := rotateAs(t, db, owner, keyID)
	if err != nil {
		t.Fatalf("owner rotating again: %v", err)
	}

	t.Run("each rotation yields a new value and stores it", func(t *testing.T) {
		if first == created || second == first || second == created {
			t.Fatalf("values repeat: created=%s first=%s second=%s", created, first, second)
		}

		if got := storedKeyValue(t, db, keyID); got != second {
			t.Fatalf("stored %s, want the last returned value %s", got, second)
		}
	})

	t.Run("the key itself is unchanged", func(t *testing.T) {
		var gotName, gotLimits string
		if err := db.QueryRow(`SELECT (metadata).name, COALESCE((spec).limits::text, '') FROM api.api_keys WHERE id = $1`, keyID).
			Scan(&gotName, &gotLimits); err != nil {
			t.Fatal(err)
		}

		if gotName != name || gotLimits != limitsBefore {
			t.Fatalf("name/limits changed: %s %s -> %s %s", name, limitsBefore, gotName, gotLimits)
		}
	})

	t.Run("the new value keeps the expiry and carries a nonce", func(t *testing.T) {
		n0, exp0 := payloadOf(t, db, created)
		n1, exp1 := payloadOf(t, db, second)

		if n0 != 48 || n1 != 48 {
			t.Fatalf("payload lengths %d and %d, want 48 for values issued with a nonce", n0, n1)
		}

		if exp0 == 0 || exp1 != exp0 {
			t.Fatalf("expires_at %d after rotation, want %d", exp1, exp0)
		}
	})
}

func TestRotateApiKey_ServiceAccountKey(t *testing.T) {
	f := newSAFixture(t)
	sa := f.mustSA(t)
	key := f.mustSAKey(t, sa, nil)
	before := storedKeyValue(t, f.db, key)

	for _, tc := range []struct {
		name  string
		actor string
	}{
		{"a member of the Team", f.member},
		{"another user", f.nobody},
	} {
		t.Run(tc.name+" is refused", func(t *testing.T) {
			_, err := rotateAs(t, f.db, tc.actor, key)
			wantErr(t, tc.name, err, "not found or permission denied")
		})
	}

	t.Run("team-admin rotates", func(t *testing.T) {
		value, err := rotateAs(t, f.db, f.admin, key)
		if err != nil {
			t.Fatalf("team-admin rotating: %v", err)
		}

		if value == before || storedKeyValue(t, f.db, key) != value {
			t.Fatalf("rotation did not store a new value")
		}
	})
}

func TestRotateApiKey_KeyState(t *testing.T) {
	db := GetTestDB(t)
	owner := rawUser(t, db, "rotate-state")

	t.Run("a disabled key can be rotated", func(t *testing.T) {
		keyID, created := createUserKey(t, db, owner, nil)
		if err := commitAs(t, db, owner, func(tx *sql.Tx) error {
			_, err := tx.Exec(`SELECT api.set_api_key_limits($1, '{"disabled": true}'::jsonb)`, keyID)
			return err
		}); err != nil {
			t.Fatalf("disable: %v", err)
		}

		value, err := rotateAs(t, db, owner, keyID)
		if err != nil {
			t.Fatalf("rotating a disabled key: %v", err)
		}

		if value == created {
			t.Fatalf("rotation returned the old value")
		}

		if _, exp := payloadOf(t, db, value); exp != 0 {
			t.Fatalf("a key without expiry got expires_at %d", exp)
		}
	})

	t.Run("a key being deleted is refused", func(t *testing.T) {
		keyID, _ := createUserKey(t, db, owner, nil)
		mustExec(t, db, `UPDATE api.api_keys SET metadata.deletion_timestamp = now() WHERE id = $1`, keyID)

		_, err := rotateAs(t, db, owner, keyID)
		wantErr(t, "rotating a key being deleted", err, "10335")
	})
}

func TestApiKeySkValueOnlyChangesByRotation(t *testing.T) {
	db := GetTestDB(t)
	owner := rawUser(t, db, "skvalue-guard")
	keyID, created := createUserKey(t, db, owner, nil)

	t.Run("the owner cannot write a value of their choosing", func(t *testing.T) {
		err := commitAs(t, db, owner, func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE api.api_keys SET status.sk_value = 'sk_chosen' WHERE id = $1`, keyID)
			return err
		})
		wantErr(t, "owner setting sk_value", err, "10334")
	})

	t.Run("the owner still updates the rest of the key", func(t *testing.T) {
		if err := commitAs(t, db, owner, func(tx *sql.Tx) error {
			_, err := tx.Exec(`UPDATE api.api_keys SET status.phase = 'Created' WHERE id = $1`, keyID)
			return err
		}); err != nil {
			t.Fatalf("updating phase: %v", err)
		}
	})

	// The controller writes status through PostgREST with the value it read.
	store := NewTestStorage(t)

	t.Run("a status write carrying the current value passes", func(t *testing.T) {
		if err := store.UpdateApiKey(keyID, &v1.ApiKey{Status: &v1.ApiKeyStatus{
			Phase: v1.ApiKeyPhaseCREATED, SkValue: created,
		}}); err != nil {
			t.Fatalf("status write: %v", err)
		}
	})

	t.Run("a status write carrying another value is refused", func(t *testing.T) {
		err := store.UpdateApiKey(keyID, &v1.ApiKey{Status: &v1.ApiKeyStatus{
			Phase: v1.ApiKeyPhaseCREATED, SkValue: "sk_stale",
		}})
		wantErr(t, "service-role status write with another value", err, "10334")

		if got := storedKeyValue(t, db, keyID); got != created {
			t.Fatalf("stored value changed to %s", got)
		}
	})
}
