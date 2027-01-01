# Database & Auth

> PostgreSQL schema, RLS policies, migration workflow, and authentication / authorization in one place. Read this before touching DB or auth code.

## PostgreSQL + PostgREST Model

- **Single source of truth**: the database schema *is* the API. PostgREST derives the REST surface automatically from the schema.
- **RLS (row-level security)**: authorization is pushed down into the database. PostgREST forwards the JWT as a session variable, and policies key off it.
- **Validation triggers**: field constraints, referential checks, and state machines live as triggers that raise errors with actionable hints.

## Migration Rules

- Location: `db/migrations/`.
- Naming: `NNN_<description>.up.sql` + `NNN_<description>.down.sql`.
- Numbering: each `NNN` must be unique across the branch. Read the highest number in use rather than trusting a number written down here — `ls db/migrations | sed -E 's/_.*//' | sort -n | tail -1` — and start at the next one.
- Any migration that touches RLS or permissions must ship with an integration test under `db/dbtest/`.
- **Redefining an existing function**: `CREATE OR REPLACE` replaces the whole body, so base it on the *latest* migration that defines the function, not the first one you find. `grep -l 'FUNCTION api.<name>' db/migrations/*.up.sql` lists them all — copying an older body silently reverts every change made in between.
- **Released migrations are immutable**: once a migration file exists on the base branch, do not modify, rename, or delete it. If deployed SQL must be undone, add a later reversible migration instead of rewriting history.
- **Error codes**: a new `"code": "10xxx"` needs a line in `internal/errorcodes/registry.txt`. See [API Error Codes](coding-standards.md#api-error-codes).
- **Schema reload belongs to seed SQL**: `db/seed/999_notify_pgrst.sql` sends the PostgREST schema reload notification. New migrations must not add `NOTIFY pgrst, 'reload schema'`.

> ⚠️ **Pair rule (new migrations)**: every new migration must ship `.up.sql` and `.down.sql` together; a missing `.down.sql` breaks rollback. `scripts/check-migrations.sh` enforces this together with historical-file immutability, version uniqueness, and the seed-owned schema-reload rule.
>
> **Historical exception**: migrations `001_rbac`, `002_user-extend`, `003_resources`, and `005_kong` are bootstrap SQL without rollback files. These pre-date the rule and are grandfathered in; the hook ignores them.

> ⚠️ **Unique version rule**: two migrations may not share a number. Git will not catch it — `085_a.up.sql` and `085_b.up.sql` are two unrelated new files, so two PRs claiming the same number both merge green, and it is golang-migrate that rejects the duplicate source when the deploy runs the migrations. `scripts/check-migrations.sh` enforces this in the pre-commit hook and in CI. If your branch has been open a while, rebase before merging: someone else may have taken your number. The check runs against the base at CI time, so two PRs that are green on their own can still collide once both merge. To repair a collision that reached the base branch, rename the later-merged migration to the next free number without changing its content; this exact rename is the one exception to the immutability rule that the check allows.

`db/migrations/LATEST` contains the complete name of the highest-numbered migration (for example, `118_endpoint_served_models`). With `make install-hooks`, pre-commit generates and stages it from the staged migration filenames; unstaged and untracked migrations are excluded. Without the hook, stage your migrations and run `bash scripts/check-migrations.sh --update-latest`. CI checks that the committed marker matches the committed migrations.

Concurrent additions such as `116_a` and `116_b` change the same marker line to different values, producing a Git conflict after one branch merges. Rebase, renumber your migration above the latest base version, then regenerate the marker. Keep the uniqueness check: resolving the marker conflict alone does not fix duplicate versions.

### Migration skeleton

```sql
-- NNN_add_xxx.up.sql
BEGIN;

ALTER TABLE api.resource
  ADD COLUMN new_field TEXT NOT NULL DEFAULT '';

-- RLS policy (isolate by workspace)
CREATE POLICY resource_workspace_isolation ON api.resource
  FOR ALL
  USING (workspace_id = current_setting('request.jwt.claims', true)::json->>'workspace_id');

-- Validation trigger (returns a hint so agents/users know how to fix)
CREATE FUNCTION api.validate_resource() RETURNS trigger AS $$
BEGIN
  IF NEW.new_field = '' THEN
    RAISE EXCEPTION USING
      ERRCODE = 'P0001',
      MESSAGE = 'new_field cannot be empty',
      HINT = 'Set new_field to a non-empty value';
  END IF;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;

COMMIT;
```

```sql
-- NNN_add_xxx.down.sql
BEGIN;
DROP POLICY IF EXISTS resource_workspace_isolation ON api.resource;
DROP FUNCTION IF EXISTS api.validate_resource();
ALTER TABLE api.resource DROP COLUMN IF EXISTS new_field;
COMMIT;
```

## Testing

- Unit tests: no real DB; use the mocks generated under `pkg/storage/mocks`.
- Integration tests: `db/dbtest/` spins up a real PostgreSQL + GoTrue.
- Command: `make db-test`.

> ⚠️ **JWT claims in tests**: the helpers in `db/dbtest/helper.go` set the legacy
> per-claim GUCs (`request.jwt.claim.sub`). PostgREST 10 dropped those and only
> sets `request.jwt.claims` (a single JSON value); we run PostgREST 14. `auth.uid()`
> reads both, so tests using `sub` pass either way — but SQL that reads any *other*
> claim from a legacy GUC is dead code in production while still passing here. That
> is how NEU-579 went unnoticed. When a migration reads a claim, read it as
> `NULLIF(current_setting('request.jwt.claims', true), '')::jsonb ->> '<claim>'`
> and assert it with a test that sets the JSON form.

## Row-Level Security

Authorization is enforced inside the database. Every protected resource table needs RLS policies that combine two checks:

- **Workspace isolation** — the row's `workspace_id` must match the JWT claim.
- **Permission check** — `has_permission(user, action, workspace)` validates the user's role + action against the `roles` and `role_assignments` tables.

### Policy pattern

```sql
CREATE POLICY resource_read ON api.resource
  FOR SELECT
  USING (
    has_permission(
      auth.uid(),
      'resource:read',
      (metadata).workspace
    )
  );
```

`has_permission()` is defined in `db/migrations/001_rbac.up.sql`. JWT issuance and API-key-to-JWT exchange are HTTP middleware concerns and live in `internal/middleware/auth.go` — out of scope for this file.

## Adding a New Resource Type

The full 11-step checklist lives in [`playbooks.md#adding-a-new-resource-type`](playbooks.md#adding-a-new-resource-type). This file focuses on the database-layer pieces (steps 3 and 4 in the checklist).

## Common Errors and Fixes

| Symptom | Root cause | Fix |
|---------|------------|-----|
| PostgREST returns 401 | JWT expired or claims missing | Inspect token refresh in `internal/auth/` |
| PostgREST returns `[]` when data exists | RLS policy doesn't cover the current workspace | Add `USING (workspace_id = ...)` in the migration |
| Migration passes locally, fails in CI | Depends on state not created by this migration | Split into self-contained sequential migrations |
| `db-test` hangs on startup | Stale docker-compose volumes | `make db-test-clean` |

## Files to know

- `db/docker-compose.test.yml` — test-environment compose file.
- `db/migrations/001_rbac.up.sql` — initial schema (start reading here).
- `internal/middleware/auth.go` — JWT verification and API-key-to-JWT exchange.
- `internal/auth/` — GoTrue client (login, token issue/refresh).
- `pkg/storage/` — PostgREST client.
