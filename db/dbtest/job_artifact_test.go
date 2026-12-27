package dbtest

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"testing"

	"github.com/neutree-ai/neutree/pkg/storage"
)

// putJobArtifact calls put_job_artifact as neutree-api does: as service_role.
func putJobArtifact(t *testing.T, db *sql.DB, jobID int, name, contentType, data string, parseJSON bool, maxFiles int, maxBytes int64) string {
	t.Helper()
	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE service_role"); err != nil {
		t.Fatalf("failed to set role: %v", err)
	}

	var result string
	if err := tx.QueryRowContext(ctx, `SELECT api.put_job_artifact($1, $2, $3, encode(convert_to($4, 'UTF8'), 'base64'), 'sha', $5, $6, $7)`,
		jobID, name, contentType, data, parseJSON, maxFiles, maxBytes).Scan(&result); err != nil {
		t.Fatalf("put_job_artifact failed: %v", err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	return result
}

func TestJobArtifacts_Put(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	jobID := createJob(t, tx, "job-artifact-put", "job-art-a")
	endedID := createJob(t, tx, "job-artifact-ended", "job-art-a")

	if err = tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	if _, err := db.ExecContext(ctx, `UPDATE api.jobs SET status = ROW('Succeeded', NULL, NULL, NULL, NULL, NULL, 0, 'job-x')::api.job_status WHERE id = $1`, endedID); err != nil {
		t.Fatalf("failed to end job: %v", err)
	}

	const mib = int64(1 << 20)

	if got := putJobArtifact(t, db, jobID, "result.json", "application/json", `{"count": 1}`, true, 3, mib); got != "ok" {
		t.Fatalf("first upload: got %q", got)
	}

	// Same name again: replaced, not counted twice.
	if got := putJobArtifact(t, db, jobID, "result.json", "application/json", `{"count": 22}`, true, 3, mib); got != "ok" {
		t.Fatalf("overwrite: got %q", got)
	}

	var (
		count int
		size  int64
		value sql.NullString
	)

	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(size), MAX(data_json->>'count') FROM api.job_artifacts WHERE job_id = $1`, jobID).
		Scan(&count, &size, &value); err != nil {
		t.Fatalf("query failed: %v", err)
	}

	if count != 1 || size != int64(len(`{"count": 22}`)) || value.String != "22" {
		t.Errorf("after overwrite: count=%d size=%d value=%q, want 1, %d, 22", count, size, value.String, len(`{"count": 22}`))
	}

	if got := putJobArtifact(t, db, jobID, "broken.json", "application/json", `{not json`, true, 3, mib); got != "ok" {
		t.Fatalf("invalid json upload: got %q", got)
	}

	var parsed bool
	if err := db.QueryRowContext(ctx, `SELECT data_json IS NOT NULL FROM api.job_artifacts WHERE job_id = $1 AND name = 'broken.json'`, jobID).
		Scan(&parsed); err != nil {
		t.Fatalf("query failed: %v", err)
	}

	if parsed {
		t.Error("a file that does not parse as JSON must have no data_json")
	}

	if got := putJobArtifact(t, db, jobID, "c.txt", "text/plain", "c", false, 2, mib); got != "too_many_files" {
		t.Errorf("file limit: got %q", got)
	}

	if got := putJobArtifact(t, db, jobID, "c.txt", "text/plain", "0123456789", false, 3, 25); got != "quota_exceeded" {
		t.Errorf("size limit: got %q", got)
	}

	if got := putJobArtifact(t, db, endedID, "late.txt", "text/plain", "x", false, 3, mib); got != "conflict" {
		t.Errorf("ended job: got %q", got)
	}

	if got := putJobArtifact(t, db, -1, "x.txt", "text/plain", "x", false, 3, mib); got != "not_found" {
		t.Errorf("missing job: got %q", got)
	}

	if _, err := db.ExecContext(ctx, `DELETE FROM api.jobs WHERE id = $1`, jobID); err != nil {
		t.Fatalf("failed to delete job: %v", err)
	}

	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM api.job_artifacts WHERE job_id = $1`, jobID).Scan(&count); err != nil {
		t.Fatalf("query failed: %v", err)
	}

	if count != 0 {
		t.Errorf("artifacts must be deleted with their job, %d left", count)
	}
}

func TestJobArtifacts_RLS(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	jobID := createJob(t, tx, "job-artifact-rls", "job-art-rls")
	reader := createUserWithPermissions(t, tx, "job-art-reader", "job-art-reader@example.com", []string{"job:read", "job:create", "job:update"})
	outsider := createUserWithPermissions(t, tx, "job-art-outsider", "job-art-outsider@example.com", []string{"endpoint:read"})

	if err = tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	if got := putJobArtifact(t, db, jobID, "result.json", "application/json", `{}`, true, 32, 1<<20); got != "ok" {
		t.Fatalf("upload: got %q", got)
	}

	count := func(userID string) int {
		var n int

		if err := executeAsUser(t, db, userID, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM api.job_artifacts WHERE job_id = $1`, jobID).Scan(&n)
		}); err != nil {
			t.Fatalf("query as %s failed: %v", userID, err)
		}

		return n
	}

	if got := count(reader); got != 1 {
		t.Errorf("job:read should see the artifact, got %d rows", got)
	}

	if got := count(outsider); got != 0 {
		t.Errorf("a user without job:read should see no artifacts, got %d rows", got)
	}

	if err := executeAsUser(t, db, reader, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO api.job_artifacts (job_id, workspace, name, content_type, size, sha256, data)
			VALUES ($1, 'job-art-rls', 'forged.txt', 'text/plain', 1, 'x', 'x')`, jobID)
		return err
	}); err == nil {
		t.Error("users must not write artifacts directly")
	}

	if err := executeAsUser(t, db, reader, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `SELECT api.put_job_artifact($1, 'forged.txt', 'text/plain', 'eA==', 'x', FALSE, 32, 1048576)`, jobID)
		return err
	}); err == nil {
		t.Error("users must not call put_job_artifact")
	}
}

// TestJobArtifacts_PostgRESTContract checks the wire formats neutree-api
// relies on: the RPC result is a bare string, and bytea comes back as \x hex.
func TestJobArtifacts_PostgRESTContract(t *testing.T) {
	db := GetTestDB(t)
	s := NewTestStorage(t)

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	jobID := createJob(t, tx, "job-artifact-wire", "job-art-wire")

	if err = tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	content := []byte{0x00, 0xff, '{', '}', '\n'}

	var result string
	if err := s.CallDatabaseFunction("put_job_artifact", map[string]interface{}{
		"p_job_id": jobID, "p_name": "bin.dat", "p_content_type": "application/octet-stream",
		"p_data": base64.StdEncoding.EncodeToString(content), "p_sha256": "x", "p_parse_json": false,
		"p_max_files": 32, "p_max_total_bytes": 1 << 20,
	}, &result); err != nil {
		t.Fatalf("rpc failed: %v", err)
	}

	if result != "ok" {
		t.Fatalf("rpc result %q, want ok", result)
	}

	var rows []struct {
		Data string `json:"data"`
	}
	if err := s.GenericQuery(storage.JOB_ARTIFACT_TABLE, "data", []storage.Filter{
		{Column: "job_id", Operator: "eq", Value: strconv.Itoa(jobID)}, {Column: "name", Operator: "eq", Value: "bin.dat"},
	}, &rows); err != nil {
		t.Fatalf("query failed: %v", err)
	}

	if len(rows) != 1 || rows[0].Data != `\x`+hex.EncodeToString(content) {
		t.Errorf("got %+v, want one row with \\x%s", rows, hex.EncodeToString(content))
	}
}
