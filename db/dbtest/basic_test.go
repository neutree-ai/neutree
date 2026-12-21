package dbtest

import (
	"context"
	"database/sql"
	"testing"
)

func TestDatabaseSetup(t *testing.T) {
	db := GetTestDB(t)
	ctx := context.Background()

	t.Run("schemas exist", func(t *testing.T) {
		var exists bool

		// Check api schema
		err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM information_schema.schemata WHERE schema_name = 'api')").Scan(&exists)
		if err != nil {
			t.Fatalf("failed to check api schema: %v", err)
		}
		if !exists {
			t.Error("api schema does not exist")
		}

		// Check auth schema
		err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM information_schema.schemata WHERE schema_name = 'auth')").Scan(&exists)
		if err != nil {
			t.Fatalf("failed to check auth schema: %v", err)
		}
		if !exists {
			t.Error("auth schema does not exist")
		}
	})

	t.Run("extensions exist", func(t *testing.T) {
		var exists bool

		// Check pgcrypto extension
		err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname = 'pgcrypto')").Scan(&exists)
		if err != nil {
			t.Fatalf("failed to check pgcrypto extension: %v", err)
		}
		if !exists {
			t.Error("pgcrypto extension does not exist")
		}
	})

	t.Run("basic tables exist", func(t *testing.T) {
		tables := []string{"workspaces", "endpoints", "jobs", "clusters", "static_node_clusters", "static_nodes", "roles"}

		for _, table := range tables {
			var exists bool
			query := "SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema = 'api' AND table_name = $1)"
			err := db.QueryRowContext(ctx, query, table).Scan(&exists)
			if err != nil {
				t.Fatalf("failed to check table %s: %v", table, err)
			}
			if !exists {
				t.Errorf("table api.%s does not exist", table)
			}
		}
	})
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
