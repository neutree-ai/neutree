package dbtest

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// createJob inserts a job with a complete spec and returns its ID.
func createJob(t *testing.T, tx *sql.Tx, name, workspace string) int {
	t.Helper()

	var jobID int

	err := tx.QueryRowContext(context.Background(), `
		INSERT INTO api.jobs (api_version, kind, spec, metadata)
		VALUES (
			'v1',
			'Job',
			ROW('c1', 'busybox', ARRAY['sh', '-c', 'echo hi'], '{"A": "1"}'::jsonb, NULL, 60, FALSE)::api.job_spec,
			ROW($1, NULL, $2, NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata
		)
		RETURNING id
	`, name, workspace).Scan(&jobID)
	if err != nil {
		t.Fatalf("failed to create job: %v", err)
	}

	return jobID
}

func TestJobRLS_PermissionMatrix(t *testing.T) {
	adminDB := GetTestDB(t)
	ctx := context.Background()

	tx, err := adminDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	createJob(t, tx, "job-rls-visible", "job-rls-a")
	reader := createUserWithPermissions(t, tx, "job-rls-reader", "job-rls-reader@example.com",
		[]string{"job:read"})
	creator := createUserWithPermissions(t, tx, "job-rls-creator", "job-rls-creator@example.com",
		[]string{"job:read", "job:create"})
	outsider := createUserWithPermissions(t, tx, "job-rls-outsider", "job-rls-outsider@example.com",
		[]string{"endpoint:read"})

	if err = tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	count := func(userID string) int {
		var n int

		if err := executeAsUser(t, adminDB, userID, func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM api.jobs WHERE (metadata).name = 'job-rls-visible'`).Scan(&n)
		}); err != nil {
			t.Fatalf("query as %s failed: %v", userID, err)
		}

		return n
	}

	if got := count(reader); got != 1 {
		t.Errorf("job:read should see the job, got %d rows", got)
	}

	if got := count(outsider); got != 0 {
		t.Errorf("a user without job:read should see no jobs, got %d rows", got)
	}

	insert := func(userID string) error {
		return executeAsUser(t, adminDB, userID, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `
				INSERT INTO api.jobs (api_version, kind, spec, metadata)
				VALUES ('v1', 'Job',
					ROW('c1', 'busybox', ARRAY['true'], NULL, NULL, NULL, FALSE)::api.job_spec,
					ROW('job-rls-new', NULL, 'job-rls-a', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata)
			`)

			return err
		})
	}

	if err := insert(reader); err == nil {
		t.Error("job:read must not allow creating a job")
	}

	if err := insert(creator); err != nil {
		t.Errorf("job:create should allow creating a job: %v", err)
	}
}

func TestJobRLS_UpdateRequiresPermissionInWorkspace(t *testing.T) {
	adminDB := GetTestDB(t)
	ctx := context.Background()

	tx, err := adminDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	jobID := createJob(t, tx, "job-rls-update", "job-rls-a")
	updater := createUserWithPermissions(t, tx, "job-rls-updater", "job-rls-updater@example.com",
		[]string{"job:read", "job:update"})
	reader := createUserWithPermissions(t, tx, "job-rls-ro", "job-rls-ro@example.com",
		[]string{"job:read"})

	if err = tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	cancel := `UPDATE api.jobs SET spec.cancel = TRUE WHERE id = $1`

	if err = executeAsUser(t, adminDB, reader, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, cancel, jobID)
		return err
	}); err == nil {
		t.Error("job:read must not allow cancelling a job")
	}

	if err = executeAsUser(t, adminDB, updater, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, cancel, jobID)
		return err
	}); err != nil {
		t.Errorf("job:update should allow cancelling a job: %v", err)
	}
}

func TestJobSoftDelete_RequiresDeletePermission(t *testing.T) {
	adminDB := GetTestDB(t)
	ctx := context.Background()

	tx, err := adminDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	jobID := createJob(t, tx, "job-soft-delete", "job-ws-a")
	updater := createUserWithPermissions(t, tx, "job-updater", "job-updater@example.com",
		[]string{"job:read", "job:update"})
	deleter := createUserWithPermissions(t, tx, "job-deleter", "job-deleter@example.com",
		[]string{"job:read", "job:delete"})

	if err = tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	softDelete := `UPDATE api.jobs SET metadata.deletion_timestamp = now() WHERE id = $1`

	// job:update alone cannot soft delete.
	if err = executeAsUser(t, adminDB, updater, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, softDelete, jobID)
		return err
	}); err == nil {
		t.Fatal("job:update must not allow soft delete")
	}

	if err = executeAsUser(t, adminDB, deleter, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, softDelete, jobID)
		if err != nil {
			return err
		}

		if rows, _ := result.RowsAffected(); rows != 1 {
			t.Fatalf("expected 1 row affected, got %d", rows)
		}

		return nil
	}); err != nil {
		t.Fatalf("job:delete should soft delete: %v", err)
	}
}

func TestJobSoftDelete_CannotModifySpec(t *testing.T) {
	adminDB := GetTestDB(t)
	ctx := context.Background()

	tx, err := adminDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}

	jobID := createJob(t, tx, "job-soft-delete-spec", "job-ws-a")
	deleter := createUserWithPermissions(t, tx, "job-deleter-spec", "job-deleter-spec@example.com",
		[]string{"job:read", "job:delete"})

	if err = tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	err = executeAsUser(t, adminDB, deleter, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE api.jobs
			SET metadata.deletion_timestamp = now(), spec.cancel = TRUE
			WHERE id = $1
		`, jobID)

		return err
	})
	if err == nil || !strings.Contains(err.Error(), "Cannot modify spec during soft delete") {
		t.Fatalf("expected the soft delete trigger to refuse a spec change, got: %v", err)
	}
}

func TestJobMetadataValidation(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	insert := func(name, workspace string) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.jobs (api_version, kind, spec, metadata)
			VALUES ('v1', 'Job',
				ROW('c1', 'busybox', ARRAY['true'], NULL, NULL, NULL, FALSE)::api.job_spec,
				ROW(NULLIF($1, ''), NULL, NULLIF($2, ''), NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata)
		`, name, workspace)

		return err
	}

	cases := []struct {
		name      string
		jobName   string
		workspace string
		wantCode  string
	}{
		{"valid", "job-valid", "test-workspace", ""},
		{"name missing", "", "test-workspace", "10001"},
		{"workspace missing", "job-no-ws", "", "10002"},
		{"name has uppercase", "Job-Upper", "test-workspace", "10003"},
		{"workspace has uppercase", "job-bad-ws", "Test-Workspace", "10005"},
		{"name too long", strings.Repeat("a", 64), "test-workspace", "10004"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := insert(tc.jobName, tc.workspace)

			if tc.wantCode == "" {
				if err != nil {
					t.Fatalf("expected success, got %v", err)
				}

				return
			}

			if err == nil || !strings.Contains(err.Error(), tc.wantCode) {
				t.Fatalf("expected error code %s, got %v", tc.wantCode, err)
			}
		})
	}

	t.Run("name is unique within a workspace only", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("failed to begin transaction: %v", err)
		}
		defer func() { _ = tx.Rollback() }()

		createJob(t, tx, "job-unique", "job-uniq-a")
		createJob(t, tx, "job-unique", "job-uniq-b")

		_, err = tx.ExecContext(ctx, `
			INSERT INTO api.jobs (api_version, kind, spec, metadata)
			VALUES ('v1', 'Job',
				ROW('c1', 'busybox', ARRAY['true'], NULL, NULL, NULL, FALSE)::api.job_spec,
				ROW('job-unique', NULL, 'job-uniq-a', NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata)
		`)
		if err == nil || !strings.Contains(err.Error(), "jobs_name_workspace_unique_idx") {
			t.Fatalf("expected unique violation, got %v", err)
		}
	})
}

// status, id, name and workspace of a job select the object on the cluster, so
// only the control plane may set them. Runs through PostgREST because the
// trigger depends on the role PostgREST switches to.
func TestJobControlPlaneFields(t *testing.T) {
	db := GetTestDB(t)
	s := NewTestStorage(t)

	tx, err := db.Begin()
	if err != nil {
		t.Fatalf("failed to begin transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	token := tokenOf(t, createUserWithPermissions(t, tx, "job-fields", "job-fields@example.com",
		[]string{"job:read", "job:create", "job:update", "job:delete"}))

	if err = tx.Commit(); err != nil {
		t.Fatalf("failed to commit: %v", err)
	}

	one := func(t *testing.T, code int, body string) v1.Job {
		t.Helper()

		var jobs []v1.Job
		if code >= http.StatusBadRequest {
			t.Fatalf("request failed: %d %s", code, body)
		}

		if err := json.Unmarshal([]byte(body), &jobs); err != nil || len(jobs) != 1 {
			t.Fatalf("want one job, got %s (%v)", body, err)
		}

		return jobs[0]
	}

	const (
		spec    = `{"cluster": "c1", "image": "busybox", "command": ["true"]}`
		running = `"status": {"phase": "Running", "runtime_ref": "job-1"}`
	)

	create := func(t *testing.T, name, extra string) v1.Job {
		t.Helper()

		code, body := postgrestAs(t, token, http.MethodPost, "/jobs",
			`{"api_version": "v1", "kind": "Job", "metadata": {"name": "`+name+`", "workspace": "job-fields"}, "spec": `+spec+extra+`}`)

		return one(t, code, body)
	}
	path := func(job v1.Job) string { return "/jobs?id=eq." + strconv.Itoa(job.ID) }
	patch := func(job v1.Job, body string) (int, string) {
		return postgrestAs(t, token, http.MethodPatch, path(job), body)
	}

	t.Run("create ignores status and id", func(t *testing.T) {
		job := create(t, "job-fields-create", `, "id": 987654, `+running)

		if job.ID == 987654 || job.Status != nil && *job.Status != (v1.JobStatus{}) {
			t.Errorf("got id %d, status %+v", job.ID, job.Status)
		}
	})

	t.Run("update", func(t *testing.T) {
		job := create(t, "job-fields-update", "")

		stored := v1.JobStatus{Phase: v1.JobPhaseRUNNING, RuntimeRef: "job-" + strconv.Itoa(job.ID)}
		if err := s.UpdateJob(strconv.Itoa(job.ID), &v1.Job{Status: &stored}); err != nil {
			t.Fatalf("the control plane must be able to write status: %v", err)
		}

		code, body := patch(job, `{"status": {"phase": "Succeeded", "runtime_ref": "job-1"}}`)
		if got := one(t, code, body); got.Status == nil || *got.Status != stored {
			t.Errorf("a user write changed status: %+v", got.Status)
		}

		for name, body := range map[string]string{
			"id":        `{"id": 987655}`,
			"name":      `{"metadata": {"name": "job-fields-other", "workspace": "job-fields"}}`,
			"workspace": `{"metadata": {"name": "job-fields-update", "workspace": "job-fields-other"}}`,
		} {
			if code, resp := patch(job, body); code != http.StatusBadRequest || !strings.Contains(resp, "10346") {
				t.Errorf("changing %s: got %d %s", name, code, resp)
			}
		}

		// A client that sends back the whole object, with a status that is out
		// of date by now, can still cancel, relabel and delete.
		code, body = patch(job, `{"id": `+strconv.Itoa(job.ID)+`, "status": null,
			"metadata": {"name": "job-fields-update", "workspace": "job-fields", "labels": {"a": "b"}},
			"spec": {"cluster": "c1", "image": "busybox", "command": ["true"], "cancel": true}}`)
		if got := one(t, code, body); !got.Spec.Cancel || got.Metadata.Labels["a"] != "b" || got.Status == nil || *got.Status != stored {
			t.Errorf("cancel with the whole object: %s", body)
		}

		code, body = patch(job, `{"status": null, "metadata": {"name": "job-fields-update", "workspace": "job-fields",
			"deletion_timestamp": "2026-12-01T00:00:00Z", "annotations": {"neutree.ai/force-delete": "true"}}}`)
		if got := one(t, code, body); got.GetDeletionTimestamp() == "" || !v1.IsForceDelete(got.Metadata.Annotations) || *got.Status != stored {
			t.Errorf("force delete: %s", body)
		}

		// The rest of the delete flow is the controller's.
		stored.Phase = v1.JobPhaseDELETED
		if err := s.UpdateJob(strconv.Itoa(job.ID), &v1.Job{Status: &stored}); err != nil {
			t.Fatalf("mark deleted: %v", err)
		}

		if err := s.DeleteJob(strconv.Itoa(job.ID)); err != nil {
			t.Fatalf("delete: %v", err)
		}
	})
}
