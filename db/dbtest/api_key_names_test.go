package dbtest

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
)

// apiKeyNames returns the workspace of every key get_api_key_names lists to
// userID, by key id, after prelude.
func apiKeyNames(t *testing.T, db *sql.DB, userID string, prelude func(tx *sql.Tx), workspace string) map[string]string {
	t.Helper()

	out := map[string]string{}
	if err := asUser(t, db, userID, prelude, func(tx *sql.Tx) error {
		rows, err := tx.Query(`SELECT id::text, workspace FROM api.get_api_key_names($1)`, nullable(workspace))
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var id, ws string
			if err := rows.Scan(&id, &ws); err != nil {
				return err
			}
			if _, dup := out[id]; dup {
				t.Errorf("key %s is listed twice", id)
			}
			out[id] = ws
		}

		return rows.Err()
	}); err != nil {
		t.Fatalf("get_api_key_names as %s failed: %v", userID, err)
	}

	return out
}

func TestGetAPIKeyNames_Visibility(t *testing.T) {
	db := GetTestDB(t)
	wsA, wsB := newOrgName("kn-a"), newOrgName("kn-b")

	owner := rawUser(t, db, "kn-owner")
	peer := rawUser(t, db, "kn-peer")
	reader := rawUser(t, db, "kn-reader")

	bindGlobal(t, db, peer, "workspace-user")
	bindGlobal(t, db, reader, customRole(t, db, "workspace:usage-read"))

	a1 := createTestAPIKey(t, owner, wsA, 0)
	a2 := createTestAPIKey(t, owner, wsA, 0)
	b1 := createTestAPIKey(t, owner, wsB, 0)
	peerKey := createTestAPIKey(t, peer, wsA, 0)

	// The built-in role check ignores the workspace; this one is scoped to wsA.
	onlyA := func(tx *sql.Tx) {
		mustTxExec(t, tx, `
			CREATE OR REPLACE FUNCTION api.check_role_binding(
				user_uuid UUID, required_permission api.permission_action, workspace TEXT DEFAULT NULL)
			RETURNS BOOLEAN AS $$ BEGIN
				RETURN user_uuid = '`+reader+`' AND required_permission = 'workspace:usage-read'
				   AND workspace IS NOT DISTINCT FROM '`+wsA+`';
			END; $$ LANGUAGE plpgsql SECURITY DEFINER`)
	}

	for _, tc := range []struct {
		name, user, workspace string
		prelude               func(tx *sql.Tx)
		want                  map[string]string
	}{
		{"an owner: own keys of every workspace", owner, "", nil, map[string]string{a1: wsA, a2: wsA, b1: wsB}},
		{"an owner: own keys of one workspace", owner, wsB, nil, map[string]string{b1: wsB}},
		{"a workspace-user: no key of others", peer, "", nil, map[string]string{peerKey: wsA}},
		{"a usage reader: every key of a workspace", reader, wsA, nil, map[string]string{a1: wsA, a2: wsA, peerKey: wsA}},
		{"a usage reader of one workspace: no other workspace", reader, "", onlyA, map[string]string{a1: wsA, a2: wsA, peerKey: wsA}},
		{"a usage reader of one workspace: asking for another", reader, wsB, onlyA, map[string]string{}},
		{"an unknown workspace", reader, newOrgName("kn-none"), nil, map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := apiKeyNames(t, db, tc.user, tc.prelude, tc.workspace); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}

	t.Run("a global usage reader: every workspace", func(t *testing.T) {
		got := apiKeyNames(t, db, reader, nil, "")
		for _, id := range []string{a1, a2, b1, peerKey} {
			if got[id] == "" {
				t.Errorf("key %s is missing", id)
			}
		}
	})

	t.Run("api_keys itself still shows a usage reader no key of others", func(t *testing.T) {
		if n := countAs(t, db, reader, nil, `SELECT count(*) FROM api.api_keys WHERE id = $1`, a1); n != 0 {
			t.Errorf("read %d rows, want 0", n)
		}
	})

	t.Run("a soft-deleted key keeps its name", func(t *testing.T) {
		mustExec(t, db, `UPDATE api.api_keys SET metadata.deletion_timestamp = now() WHERE id = $1`, a2)

		if got := apiKeyNames(t, db, reader, nil, wsA); got[a2] != wsA {
			t.Errorf("got %v, want %s listed", got, a2)
		}
	})
}

func TestGetAPIKeyNames_ServiceAccountKeys(t *testing.T) {
	f := newSAFixture(t)
	key := f.mustSAKey(t, f.mustSA(t), nil)

	reader := rawUser(t, f.db, "kn-sa-reader")
	bindGlobal(t, f.db, reader, customRole(t, f.db, "workspace:usage-read"))

	for _, tc := range []struct {
		name, user string
		want       bool
	}{
		{"a team-admin of its Team", f.admin, true},
		{"a usage reader", reader, true},
		{"a user outside the Team", f.nobody, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, got := apiKeyNames(t, f.db, tc.user, nil, saWorkspace)[key]; got != tc.want {
				t.Errorf("listed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGetAPIKeyNames_Unauthenticated(t *testing.T) {
	db := GetTestDB(t)
	owner := rawUser(t, db, "kn-anon")
	createTestAPIKey(t, owner, newOrgName("kn-anon"), 0)

	t.Run("anonymous may not call it", func(t *testing.T) {
		waitForPostgREST(t)

		status, body := postgrestAs(t, "", http.MethodPost, "/rpc/get_api_key_names", `{}`)
		if status != http.StatusUnauthorized {
			t.Errorf("status %d, want 401: %s", status, body)
		}
	})

	t.Run("a token without a user lists nothing", func(t *testing.T) {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()

		mustTxExec(t, tx, `SET LOCAL ROLE api_user`)

		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM api.get_api_key_names()`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("listed %d keys, want 0", n)
		}
	})
}

// The row shape is the security boundary: no key value, owner or quota.
func TestGetAPIKeyNames_Columns(t *testing.T) {
	db := GetTestDB(t)
	ws := newOrgName("kn-cols")
	owner := rawUser(t, db, "kn-cols")
	id := createTestAPIKey(t, owner, ws, 1000)
	mustExec(t, db, `UPDATE api.api_keys SET metadata.name = 'k', metadata.display_name = 'My key' WHERE id = $1`, id)

	var raw []byte
	if err := asUser(t, db, owner, nil, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT to_jsonb(k) FROM api.get_api_key_names($1) k`, ws).Scan(&raw)
	}); err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}

	want := map[string]any{"id": id, "workspace": ws, "name": "k", "display_name": "My key"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
