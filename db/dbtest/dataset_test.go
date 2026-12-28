package dbtest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
)

const (
	validAccessLogSpec = `ROW('access-log', ROW('qwen', '2026-12-20T01:00:00Z', '2026-12-20T02:00:00Z', NULL, NULL, NULL, NULL)::api.dataset_access_log, NULL)::api.dataset_spec`
	builtinSpec        = `ROW('builtin', NULL, NULL)::api.dataset_spec`
)

// execAsServiceRole runs statements the way the control plane does.
func execAsServiceRole(t *testing.T, db *sql.DB, fn func(*sql.Tx) error) error {
	t.Helper()

	return execWithContext(t, db, []SetContextFunc{func(tx *sql.Tx) error {
		_, err := tx.Exec("SET LOCAL ROLE service_role")
		return err
	}}, fn)
}

func insertDataset(tx *sql.Tx, name, workspace, spec, status string) (int, error) {
	var id int

	err := tx.QueryRow(`
		INSERT INTO api.datasets (api_version, kind, metadata, spec, status)
		VALUES ('v1', 'Dataset',
			ROW($1, NULL, $2, NULL, NULL, NULL, '{}'::json, '{}'::json)::api.metadata, `+spec+`, `+status+`)
		RETURNING id`, name, workspace).Scan(&id)

	return id, err
}

func createDataset(t *testing.T, db *sql.DB, name, workspace, spec, status string) int {
	t.Helper()

	var id int

	if err := execAsServiceRole(t, db, func(tx *sql.Tx) error {
		var err error
		id, err = insertDataset(tx, name, workspace, spec, status)

		return err
	}); err != nil {
		t.Fatalf("failed to create dataset %s: %v", name, err)
	}

	return id
}

func createDatasetUser(t *testing.T, db *sql.DB, name string, permissions ...string) string {
	t.Helper()

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	id := createUserWithPermissions(t, tx, name, name+"@example.com", permissions)

	if err := tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	return id
}

// requireDatasetErr checks the code; an empty code means success.
func requireDatasetErr(t *testing.T, err error, code string) {
	t.Helper()

	if code == "" {
		if err != nil {
			t.Fatalf("expected success, got %v", err)
		}

		return
	}

	if err == nil || !strings.Contains(err.Error(), code) {
		t.Fatalf("expected error %s, got %v", code, err)
	}
}

func TestDatasetRLS(t *testing.T) {
	db := GetTestDB(t)

	createDataset(t, db, "ds-rls", "ds-rls-ws", validAccessLogSpec, "NULL")

	reader := createDatasetUser(t, db, "ds-reader", "dataset:read")
	outsider := createDatasetUser(t, db, "ds-outsider", "endpoint:trace-read")

	count := func(userID, table string) int {
		var n int

		if err := executeAsUser(t, db, userID, func(tx *sql.Tx) error {
			return tx.QueryRow(`SELECT COUNT(*) FROM api.` + table).Scan(&n)
		}); err != nil {
			t.Fatalf("query failed: %v", err)
		}

		return n
	}

	if count(reader, "datasets") == 0 {
		t.Error("dataset:read should see datasets")
	}

	if n := count(outsider, "datasets"); n != 0 {
		t.Errorf("a user without dataset:read sees %d datasets", n)
	}

	// Without dataset:create the insert is refused even with trace-read.
	if err := executeAsUser(t, db, outsider, func(tx *sql.Tx) error {
		_, err := insertDataset(tx, "ds-rls-new", "ds-rls-ws", validAccessLogSpec, "NULL")
		return err
	}); err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Errorf("expected an RLS violation, got %v", err)
	}
}

func TestDatasetCreateRules(t *testing.T) {
	db := GetTestDB(t)

	full := createDatasetUser(t, db, "ds-create-full", "dataset:read", "dataset:create", "endpoint:trace-read")
	noTrace := createDatasetUser(t, db, "ds-create-no-trace", "dataset:read", "dataset:create", "external_endpoint:trace-read")

	spec := func(log string) string {
		return `ROW('access-log', ROW(` + log + `, NULL, NULL, NULL)::api.dataset_access_log, NULL)::api.dataset_spec`
	}

	cases := []struct {
		name, user, spec, status, code string
	}{
		{"valid", full, validAccessLogSpec, "NULL", ""},
		{"empty status object", full, validAccessLogSpec, "ROW(NULL,NULL,NULL,NULL,NULL,NULL,NULL,NULL)::api.dataset_status", ""},
		{"no trace permission", noTrace, validAccessLogSpec, "NULL", "10371"},
		{"builtin by a user", full, builtinSpec, "NULL", "10373"},
		{"status phase", full, validAccessLogSpec, "ROW('Building',NULL,NULL,NULL,NULL,NULL,NULL,NULL)::api.dataset_status", "10373"},
		{"status job_id", full, validAccessLogSpec, "ROW(NULL,NULL,NULL,NULL,7,NULL,NULL,NULL)::api.dataset_status", "10373"},
		{"no spec", full, "NULL", "NULL", "10370"},
		{"unknown source", full, `ROW('upload', NULL, NULL)::api.dataset_spec`, "NULL", "10370"},
		{"no access_log", full, `ROW('access-log', NULL, NULL)::api.dataset_spec`, "NULL", "10370"},
		{"no start", full, spec(`'e', NULL, '2026-12-20T02:00:00Z', 1`), "NULL", "10370"},
		{"no end", full, spec(`'e', '2026-12-20T02:00:00Z', NULL, 1`), "NULL", "10370"},
		{"start equals end", full, spec(`'e', '2026-12-20T02:00:00Z', '2026-12-20T02:00:00Z', 1`), "NULL", "10370"},
		{"infinite start", full, spec(`'e', '-infinity', '2026-12-20T02:00:00Z', 1`), "NULL", "10370"},
		{"zero max_requests", full, spec(`'e', '2026-12-20T01:00:00Z', '2026-12-20T02:00:00Z', 0`), "NULL", "10370"},
		{"5001 max_requests", full, spec(`'e', '2026-12-20T01:00:00Z', '2026-12-20T02:00:00Z', 5001`), "NULL", "10370"},
		{"5000 max_requests", full, spec(`'e', '2026-12-20T01:00:00Z', '2026-12-20T02:00:00Z', 5000`), "NULL", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireDatasetErr(t, executeAsUser(t, db, tc.user, func(tx *sql.Tx) error {
				id, err := insertDataset(tx, "ds-create", "ds-create-ws", tc.spec, tc.status)
				if err != nil {
					return err
				}

				var (
					maxRequests int
					cancel      sql.NullBool
				)

				if err := tx.QueryRow(`SELECT ((spec).access_log).max_requests, (spec).cancel FROM api.datasets WHERE id = $1`, id).
					Scan(&maxRequests, &cancel); err != nil {
					return err
				}

				if tc.name == "valid" && (maxRequests != 1000 || !cancel.Valid || cancel.Bool) {
					t.Errorf("defaults not applied: max_requests=%d cancel=%v", maxRequests, cancel)
				}

				return nil
			}), tc.code)
		})
	}
}

func TestDatasetAccessLogFilters(t *testing.T) {
	db := GetTestDB(t)

	const key = "6f1c2d3e-0000-4000-8000-000000000001"

	endpointOnly := createDatasetUser(t, db, "ds-filter-endpoint", "dataset:read", "dataset:create", "endpoint:trace-read")
	both := createDatasetUser(t, db, "ds-filter-both", "dataset:read", "dataset:create", "endpoint:trace-read",
		"external_endpoint:trace-read")

	// The fields are endpoint_type, endpoint, api_key_id and model.
	spec := func(endpointType, endpoint, apiKeyID, model string) string {
		return `ROW('access-log', ROW(` + endpoint + `, '2026-12-20T01:00:00Z', '2026-12-20T02:00:00Z', NULL, ` +
			endpointType + `, ` + apiKeyID + `, ` + model + `)::api.dataset_access_log, NULL)::api.dataset_spec`
	}

	cases := []struct {
		name, user, spec, code string
		want                   map[string]any // stored filters; absent means null
	}{
		{"no filter", both, spec("NULL", "NULL", "NULL", "NULL"), "", map[string]any{}},
		{"no filter without external trace-read", endpointOnly, spec("NULL", "NULL", "NULL", "NULL"), "",
			map[string]any{"endpoint_type": "endpoint"}},
		{"empty strings", both, spec("''", "''", "''", "''"), "", map[string]any{}},
		{"endpoint defaults to Endpoint", both, spec("NULL", "'qwen'", "NULL", "NULL"), "",
			map[string]any{"endpoint_type": "endpoint", "endpoint": "qwen"}},
		{"external endpoint", both, spec("'external-endpoint'", "'gpt'", "NULL", "NULL"), "",
			map[string]any{"endpoint_type": "external-endpoint", "endpoint": "gpt"}},
		{"all external endpoints", both, spec("'external-endpoint'", "NULL", "NULL", "NULL"), "",
			map[string]any{"endpoint_type": "external-endpoint"}},
		{"external without external trace-read", endpointOnly, spec("'external-endpoint'", "'gpt'", "NULL", "NULL"), "10371", nil},
		{"API key only", endpointOnly, spec("NULL", "NULL", "'"+key+"'", "NULL"), "",
			map[string]any{"endpoint_type": "endpoint", "api_key_id": key}},
		{"API key in upper case", both, spec("NULL", "NULL", "'"+strings.ToUpper(key)+"'", "'qwen3'"), "",
			map[string]any{"api_key_id": key, "model": "qwen3"}},
		{"all filters", both, spec("'endpoint'", "'qwen'", "'"+key+"'", "'qwen3'"), "",
			map[string]any{"endpoint_type": "endpoint", "endpoint": "qwen", "api_key_id": key, "model": "qwen3"}},
		{"unknown endpoint type", both, spec("'model'", "'qwen'", "NULL", "NULL"), "10370", nil},
		{"invalid UUID", both, spec("NULL", "NULL", "'not-a-uuid'", "NULL"), "10370", nil},
		{"UUID with a suffix", both, spec("NULL", "NULL", "'"+key+`" OR *'`, "NULL"), "10370", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireDatasetErr(t, executeAsUser(t, db, tc.user, func(tx *sql.Tx) error {
				id, err := insertDataset(tx, "ds-filter", "ds-filter-ws", tc.spec, "NULL")
				if err != nil {
					return err
				}

				var raw []byte
				if err := tx.QueryRow(`SELECT jsonb_strip_nulls(to_jsonb((spec).access_log)) - 'start_time' - 'end_time' - 'max_requests'
					FROM api.datasets WHERE id = $1`, id).Scan(&raw); err != nil {
					return err
				}

				got := map[string]any{}
				if err := json.Unmarshal(raw, &got); err != nil {
					return err
				}

				want, _ := json.Marshal(tc.want)
				gotJSON, _ := json.Marshal(got)

				if string(want) != string(gotJSON) {
					t.Errorf("stored filters %s, want %s", gotJSON, want)
				}

				return nil
			}), tc.code)
		})
	}
}

func TestDatasetUpdateRules(t *testing.T) {
	db := GetTestDB(t)

	id := createDataset(t, db, "ds-update", "ds-update-ws", validAccessLogSpec, "NULL")
	cancelled := createDataset(t, db, "ds-update-cancelled", "ds-update-ws",
		strings.Replace(validAccessLogSpec, "NULL)::api.dataset_spec", "TRUE)::api.dataset_spec", 1), "NULL")
	final := createDataset(t, db, "ds-update-final", "ds-update-ws", validAccessLogSpec,
		`ROW('Failed', NULL, NULL, NULL, 3, NULL, NULL, NULL)::api.dataset_status`)
	builtin := createDataset(t, db, "ds-update-builtin", "ds-update-ws", builtinSpec, "NULL")

	// Everything a user may hold, so only the trigger can refuse.
	all := createDatasetUser(t, db, "ds-update-all", "dataset:read", "dataset:create", "dataset:update", "dataset:delete", "endpoint:trace-read")
	updater := createDatasetUser(t, db, "ds-updater", "dataset:read", "dataset:update")
	deleter := createDatasetUser(t, db, "ds-deleter", "dataset:read", "dataset:delete")

	cases := []struct {
		name, user string
		id         int
		set, code  string
	}{
		{"cancel", updater, id, `spec.cancel = TRUE`, ""},
		{"cancel a final dataset", updater, final, `spec.cancel = TRUE`, ""},
		{"cancel without dataset:update", deleter, id, `spec.cancel = TRUE`, "row-level security"},
		{"soft delete", deleter, id, `metadata.deletion_timestamp = now()`, ""},
		{"soft delete without dataset:delete", updater, id, `metadata.deletion_timestamp = now()`, "row-level security"},
		{"soft delete with status", all, id, `metadata.deletion_timestamp = now(), status.job_id = 7`, "Cannot modify status"},
		{"revoke cancel", all, cancelled, `spec.cancel = FALSE`, "10372"},
		{"revoke cancel with null", all, cancelled, `spec.cancel = NULL`, "10372"},
		{"point job_id at another job", all, id, `status.job_id = 7`, "10373"},
		{"forge phase", all, id, `status.phase = 'Building'`, "10373"},
		{"forge summary", all, id, `status.summary = '{}'`, "10373"},
		{"cancel and forge status", all, id, `spec.cancel = TRUE, status.job_id = 7`, "10373"},
		{"change workspace", all, id, `metadata.workspace = 'other-ws'`, "10372"},
		{"rename", all, id, `metadata.name = 'other'`, "10372"},
		{"change id", all, id, `id = 424242`, "10372"},
		{"change endpoint", all, id, `spec.access_log = ROW('other', '2026-12-20T01:00:00Z', '2026-12-20T02:00:00Z', 1000, 'endpoint', NULL, NULL)::api.dataset_access_log`, "10372"},
		{"widen time range", all, id, `spec.access_log = ROW('qwen', '2020-12-20T01:00:00Z', '2026-12-20T02:00:00Z', 1000, 'endpoint', NULL, NULL)::api.dataset_access_log`, "10372"},
		{"partial spec", all, id, `spec = ROW(NULL, NULL, TRUE)::api.dataset_spec`, "10372"},
		{"become builtin", all, id, `spec.source_type = 'builtin'`, "10373"},
		{"soft delete builtin", all, builtin, `metadata.deletion_timestamp = now()`, "10373"},
		{"label builtin", all, builtin, `metadata.labels = '{"a":"b"}'`, "10373"},
		{"builtin to access-log", all, builtin, `spec = ` + validAccessLogSpec, "10373"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requireDatasetErr(t, executeAsUser(t, db, tc.user, func(tx *sql.Tx) error {
				_, err := tx.Exec(`UPDATE api.datasets SET `+tc.set+` WHERE id = $1`, tc.id)
				return err
			}), tc.code)
		})
	}

	// The spec that created a dataset must stay valid for updates.
	t.Run("send the original spec again", func(t *testing.T) {
		tracer := createDatasetUser(t, db, "ds-update-tracer", "dataset:read", "dataset:create", "dataset:update",
			"endpoint:trace-read", "external_endpoint:trace-read")

		for i, tc := range []struct{ user, log, changed string }{
			{tracer, `'qwen', %s, NULL, NULL, NULL, NULL`, `'qwen', %s, NULL, 'external-endpoint', NULL, NULL`},
			{tracer, `NULL, %s, NULL, '', 'ABCDEF00-0000-4000-8000-000000000001', ''`, `NULL, %s, NULL, 'endpoint', 'ABCDEF00-0000-4000-8000-000000000001', ''`},
			{all, `NULL, %s, NULL, NULL, NULL, NULL`, `NULL, %s, 999, NULL, NULL, NULL`},
		} {
			spec := func(log, cancel string) string {
				return `ROW('access-log', ROW(` + fmt.Sprintf(log, `'2026-12-20T01:00:00Z', '2026-12-20T02:00:00Z'`) +
					`)::api.dataset_access_log, ` + cancel + `)::api.dataset_spec`
			}

			for _, step := range []struct{ set, code string }{
				{spec(tc.log, "NULL"), ""}, {spec(tc.changed, "NULL"), "10372"}, {spec(tc.log, "TRUE"), ""},
			} {
				// executeAsUser rolls back, so each step creates its dataset.
				requireDatasetErr(t, executeAsUser(t, db, tc.user, func(tx *sql.Tx) error {
					id, err := insertDataset(tx, fmt.Sprintf("ds-update-again-%d", i), "ds-update-ws", spec(tc.log, "NULL"), "NULL")
					if err != nil {
						return err
					}

					return tx.QueryRow(`UPDATE api.datasets SET spec = `+step.set+` WHERE id = $1 RETURNING id`, id).Scan(&id)
				}), step.code)
			}
		}
	})

	t.Run("hard delete builtin", func(t *testing.T) {
		requireDatasetErr(t, executeAsUser(t, db, all, func(tx *sql.Tx) error {
			_, err := tx.Exec(`DELETE FROM api.datasets WHERE id = $1`, builtin)
			return err
		}), "10373")
	})

	t.Run("the control plane writes status and deletes builtin", func(t *testing.T) {
		requireDatasetErr(t, execAsServiceRole(t, db, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`UPDATE api.datasets SET status.phase = 'Building', status.job_id = 7 WHERE id = $1`, id); err != nil {
				return err
			}

			_, err := tx.Exec(`DELETE FROM api.datasets WHERE id = $1`, builtin)

			return err
		}), "")
	})
}

func TestDatasetContents(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()
	s := NewTestStorage(t)

	id := createDataset(t, db, "ds-content", "ds-content-ws", validAccessLogSpec, "NULL")
	content := bytes.Repeat([]byte{0x00, 0xff, 0x28, 0xb5}, 100)

	if err := execAsServiceRole(t, db, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO api.dataset_contents (dataset_id, size, sha256, data) VALUES ($1, $2, 'x', $3)`,
			id, len(content), content)

		return err
	}); err != nil {
		t.Fatalf("service_role should write contents: %v", err)
	}

	user := createDatasetUser(t, db, "ds-content-user", "dataset:read", "dataset:create", "dataset:update", "dataset:delete")

	var visible int

	if err := executeAsUser(t, db, user, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT COUNT(*) FROM api.dataset_contents`).Scan(&visible)
	}); err != nil || visible != 0 {
		t.Errorf("users must not read contents: rows=%d err=%v", visible, err)
	}

	for name, stmt := range map[string]string{
		"insert":   `INSERT INTO api.dataset_contents (dataset_id, size, sha256, data) VALUES ($1 + 1, 1, 'x', 'x')`,
		"read rpc": `SELECT api.read_dataset_content($1, 0, 10)`,
	} {
		if err := executeAsUser(t, db, user, func(tx *sql.Tx) error {
			_, err := tx.Exec(stmt, id)
			return err
		}); err == nil {
			t.Errorf("%s: users must not reach contents", name)
		}
	}

	read := func(offset, length int) *string {
		var out *string

		if err := s.CallDatabaseFunction("read_dataset_content", map[string]interface{}{
			"p_dataset_id": id, "p_offset": offset, "p_length": length,
		}, &out); err != nil {
			t.Fatalf("rpc failed: %v", err)
		}

		return out
	}

	if got := read(2, 3); got == nil || *got != "KLUA" {
		t.Errorf("partial read: got %v, want KLUA", got)
	}

	if got := read(len(content), 10); got == nil || *got != "" {
		t.Errorf("read past the end: got %v, want an empty string", got)
	}

	if _, err := db.ExecContext(ctx, `SET ROLE service_role; DELETE FROM api.datasets WHERE id = `+strconv.Itoa(id)+`; RESET ROLE`); err != nil {
		t.Fatalf("failed to delete dataset: %v", err)
	}

	if got := read(0, 10); got != nil {
		t.Error("contents must be deleted with their dataset")
	}
}

// TestDatasetPostgREST checks the status codes and bodies clients see.
func TestDatasetPostgREST(t *testing.T) {
	db := GetTestDB(t)
	NewTestStorage(t) // waits for PostgREST

	user := createDatasetUser(t, db, "ds-http", "dataset:read", "dataset:create", "dataset:update", "dataset:delete", "endpoint:trace-read")
	noTrace := createDatasetUser(t, db, "ds-http-no-trace", "dataset:read", "dataset:create")
	builtin := createDataset(t, db, "ds-http-builtin", "ds-http-ws", builtinSpec, "NULL")

	do := func(userID, method, query, body string) (int, string, []byte) {
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub": userID, "role": "api_user", "exp": time.Now().Add(time.Hour).Unix(),
		}).SignedString([]byte(TestJWTSecret))
		if err != nil {
			t.Fatal(err)
		}

		req, _ := http.NewRequest(method, GetPostgRESTURL()+"/datasets"+query, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Prefer", "return=representation")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		data, _ := io.ReadAll(resp.Body)

		var e struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(data, &e)

		return resp.StatusCode, e.Code, data
	}

	expect := func(what string, status int, code string, wantStatus int, wantCode string, body []byte) {
		t.Helper()

		if status != wantStatus || code != wantCode {
			t.Errorf("%s: got %d %q, want %d %q: %s", what, status, code, wantStatus, wantCode, body)
		}
	}

	const create = `{"api_version":"v1","kind":"Dataset","metadata":{"name":"ds-http","workspace":"ds-http-ws"},
		"spec":{"source_type":"access-log","access_log":{"endpoint":"qwen","start_time":"2026-12-20T09:00:00+08:00","end_time":"2026-12-20T02:00:00Z"}}}`

	status, code, body := do(noTrace, http.MethodPost, "", create)
	expect("create without trace-read", status, code, 403, "10371", body)

	status, code, body = do(user, http.MethodPost, "", strings.Replace(create, `{`, `{"id":999999,`, 1))
	expect("create", status, code, 201, "", body)

	var rows []struct {
		ID   int             `json:"id"`
		Spec json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(body, &rows); err != nil || len(rows) != 1 {
		t.Fatalf("unexpected create response: %s", body)
	}

	if rows[0].ID == 999999 {
		t.Error("a user must not choose the id")
	}

	// What a client does: send the complete spec with cancel set. Times count
	// by value, not by format.
	cancel := `{"source_type":"access-log","cancel":true,"access_log":{"endpoint_type":"endpoint","endpoint":"qwen","max_requests":1000,
		"start_time":"2026-12-20T01:00:00.000Z","end_time":"2026-12-20T10:00:00+08:00"}}`
	status, code, body = do(user, http.MethodPatch, "?metadata->>name=eq.ds-http", `{"spec":`+cancel+`}`)
	expect("cancel", status, code, 200, "", body)

	status, code, body = do(user, http.MethodPatch, "?metadata->>name=eq.ds-http", `{"spec":`+string(rows[0].Spec)+`}`)
	expect("revoke cancel", status, code, 400, "10372", body)

	status, code, body = do(user, http.MethodPatch, "?metadata->>name=eq.ds-http", `{"spec":{"cancel":true}}`)
	expect("partial spec", status, code, 400, "10372", body)

	status, code, body = do(user, http.MethodPatch, "?metadata->>name=eq.ds-http", `{"status":{"phase":"Building","job_id":1}}`)
	expect("write status", status, code, 403, "10373", body)

	status, code, body = do(user, http.MethodPatch, "?id=eq."+strconv.Itoa(builtin), `{"metadata":{"name":"ds-http-builtin","workspace":"ds-http-ws","deletion_timestamp":"2026-12-21T00:00:00Z"}}`)
	expect("delete builtin", status, code, 403, "10373", body)

	status, code, body = do(user, http.MethodPost, "", strings.Replace(create, `"access-log"`, `"builtin"`, 1))
	expect("create builtin", status, code, 403, "10373", body)

	status, code, body = do(user, http.MethodPatch, "?metadata->>name=eq.ds-http", `{"metadata":{"name":"ds-http","workspace":"ds-http-ws","deletion_timestamp":"2026-12-21T00:00:00Z"}}`)
	expect("soft delete", status, code, 200, "", body)
}

func TestFinishDataset(t *testing.T) {
	db := GetTestDB(t)
	s := NewTestStorage(t)

	content, info := []byte("content bytes"), []byte(`{"requests": 3}`)

	type result struct {
		Result string `json:"result"`
		SHA256 string `json:"content_sha256"`
		Size   int    `json:"content_size"`
		Info   []byte `json:"info"`
	}

	type opts struct {
		jobPhase, datasetStatus string // %JOB% in datasetStatus is the job id
		artifacts               map[string][]byte
		after                   string // runs on the dataset row $1
	}

	building := `ROW('Building', NULL, NULL, NULL, %JOB%, NULL, NULL, NULL)::api.dataset_status`
	both := map[string][]byte{"content": content, "dataset.json": info}

	setup := func(t *testing.T, name string, o opts) (datasetID, jobID int) {
		t.Helper()

		if err := execAsServiceRole(t, db, func(tx *sql.Tx) error {
			if err := tx.QueryRow(`
				INSERT INTO api.jobs (api_version, kind, metadata, spec, status)
				VALUES ('v1', 'Job', json_populate_record(NULL::api.metadata, json_build_object('name', $1::text, 'workspace', 'ds-finish-ws')),
					json_populate_record(NULL::api.job_spec, '{"cluster":"c","image":"i","command":["x"]}'),
					json_populate_record(NULL::api.job_status, json_build_object('phase', $2::text)))
				RETURNING id`, name, o.jobPhase).Scan(&jobID); err != nil {
				return err
			}

			for file, data := range o.artifacts {
				if _, err := tx.Exec(`INSERT INTO api.job_artifacts (job_id, workspace, name, content_type, size, sha256, data)
					VALUES ($1, 'ds-finish-ws', $2, 'application/octet-stream', $3, 'sha-' || $2, $4)`, jobID, file, len(data), data); err != nil {
					return err
				}
			}

			var err error
			datasetID, err = insertDataset(tx, name, "ds-finish-ws", validAccessLogSpec, strings.Replace(o.datasetStatus, "%JOB%", strconv.Itoa(jobID), 1))
			if err != nil || o.after == "" {
				return err
			}

			_, err = tx.Exec(o.after, datasetID)

			return err
		}); err != nil {
			t.Fatalf("setup failed: %v", err)
		}

		return datasetID, jobID
	}

	finish := func(t *testing.T, datasetID, jobID int) result {
		t.Helper()

		var r result
		if err := s.CallDatabaseFunction("finish_dataset", map[string]interface{}{"p_dataset_id": datasetID, "p_job_id": jobID}, &r); err != nil {
			t.Fatalf("rpc failed: %v", err)
		}

		return r
	}

	stored := func(t *testing.T, datasetID int) (n int) {
		t.Helper()

		if err := db.QueryRow(`SELECT COUNT(*) FROM api.dataset_contents WHERE dataset_id = $1`, datasetID).Scan(&n); err != nil {
			t.Fatal(err)
		}

		return n
	}

	t.Run("repeatable", func(t *testing.T) {
		datasetID, jobID := setup(t, "ds-finish-ok", opts{jobPhase: "Succeeded", datasetStatus: building, artifacts: both})

		for range 2 {
			r := finish(t, datasetID, jobID)
			if r.Result != "ok" || r.SHA256 != "sha-content" || r.Size != len(content) || !bytes.Equal(r.Info, info) {
				t.Errorf("unexpected result: %+v", r)
			}
		}

		var data []byte
		if err := db.QueryRow(`SELECT data FROM api.dataset_contents WHERE dataset_id = $1`, datasetID).Scan(&data); err != nil || !bytes.Equal(data, content) {
			t.Errorf("stored content %q, err %v", data, err)
		}
	})

	for name, tc := range map[string]struct {
		opts
		want string
	}{
		"ds-finish-other-job":  {opts{"Succeeded", `ROW('Building', NULL, NULL, NULL, 1, NULL, NULL, NULL)::api.dataset_status`, both, ""}, "conflict"},
		"ds-finish-running":    {opts{"Running", building, both, ""}, "conflict"},
		"ds-finish-phase":      {opts{"Succeeded", strings.Replace(building, "Building", "Cancelled", 1), both, ""}, "conflict"},
		"ds-finish-cancel":     {opts{"Succeeded", building, both, `UPDATE api.datasets SET spec.cancel = TRUE WHERE id = $1`}, "conflict"},
		"ds-finish-deleted":    {opts{"Succeeded", building, both, `UPDATE api.datasets SET metadata.deletion_timestamp = now() WHERE id = $1`}, "conflict"},
		"ds-finish-no-info":    {opts{"Succeeded", building, map[string][]byte{"content": content}, ""}, "missing"},
		"ds-finish-no-content": {opts{"Succeeded", building, map[string][]byte{"dataset.json": info}, ""}, "missing"},
	} {
		t.Run(name, func(t *testing.T) {
			datasetID, jobID := setup(t, name, tc.opts)

			if r := finish(t, datasetID, jobID); r.Result != tc.want || r.Info != nil {
				t.Errorf("got %+v, want %s", r, tc.want)
			}

			if n := stored(t, datasetID); n != 0 {
				t.Errorf("content was stored")
			}
		})
	}

	t.Run("missing dataset", func(t *testing.T) {
		if r := finish(t, 0, 0); r.Result != "conflict" {
			t.Errorf("got %+v", r)
		}
	})

	t.Run("not for users", func(t *testing.T) {
		user := createDatasetUser(t, db, "ds-finish-user", "dataset:read", "dataset:create", "dataset:update", "dataset:delete")
		if err := executeAsUser(t, db, user, func(tx *sql.Tx) error {
			_, err := tx.Exec(`SELECT api.finish_dataset(1, 1)`)
			return err
		}); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("expected permission denied, got %v", err)
		}
	})
}
