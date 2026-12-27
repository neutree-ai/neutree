-- ----------------------
-- Resource: Job (v1)
-- ----------------------
-- A single run of a container to completion on one cluster. spec is immutable
-- after creation except spec.cancel; the API enforces that. status, id and the
-- name and workspace belong to the control plane; a trigger enforces that.

CREATE TYPE api.job_spec AS (
    cluster TEXT,
    image TEXT,
    command TEXT[],
    env JSONB,
    resources api.resource_spec,
    timeout_seconds INTEGER,
    cancel BOOLEAN
);

CREATE TYPE api.job_status AS (
    phase TEXT,
    reason TEXT,
    error_message TEXT,
    last_transition_time TIMESTAMPTZ,
    start_time TIMESTAMPTZ,
    completion_time TIMESTAMPTZ,
    exit_code INTEGER,
    runtime_ref TEXT
);

CREATE TABLE api.jobs (
    id SERIAL PRIMARY KEY,
    api_version TEXT NOT NULL,
    kind TEXT NOT NULL,
    metadata api.metadata,
    spec api.job_spec,
    status api.job_status
);

CREATE TRIGGER update_jobs_update_timestamp
    BEFORE UPDATE ON api.jobs
    FOR EACH ROW
    EXECUTE FUNCTION update_metadata_update_timestamp_column();

CREATE TRIGGER set_jobs_default_timestamp
    BEFORE INSERT ON api.jobs
    FOR EACH ROW
    EXECUTE FUNCTION set_default_metadata_timestamp_column();

CREATE TRIGGER validate_name_on_jobs
    BEFORE INSERT OR UPDATE ON api.jobs
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_metadata_name();

CREATE TRIGGER validate_workspace_on_jobs
    BEFORE INSERT OR UPDATE ON api.jobs
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_metadata_workspace();

CREATE TRIGGER enforce_soft_delete_integrity_jobs
    BEFORE UPDATE ON api.jobs
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_soft_delete();

-- status.runtime_ref and id select the object on the cluster, so a user write
-- must not change them. A client may send back a status it read earlier, so
-- status is ignored rather than refused. RLS is inactive only for the control
-- plane (service_role) and the database owner.
CREATE FUNCTION api.protect_job_control_plane_fields()
RETURNS TRIGGER AS $$
BEGIN
    IF NOT row_security_active(TG_RELID) THEN
        RETURN NEW;
    END IF;

    IF TG_OP = 'INSERT' THEN
        NEW.id := nextval(pg_get_serial_sequence('api.jobs', 'id'));
        NEW.status := NULL;

        RETURN NEW;
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id
        OR (NEW.metadata).name IS DISTINCT FROM (OLD.metadata).name
        OR (NEW.metadata).workspace IS DISTINCT FROM (OLD.metadata).workspace THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10346","message": "id, metadata.name and metadata.workspace of a job cannot be changed","hint": "Send the current values, or create a new job"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    NEW.status := OLD.status;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER enforce_control_plane_fields_jobs
    BEFORE INSERT OR UPDATE ON api.jobs
    FOR EACH ROW
    EXECUTE FUNCTION api.protect_job_control_plane_fields();

CREATE UNIQUE INDEX jobs_name_workspace_unique_idx ON api.jobs (((metadata).workspace), ((metadata).name));

-- ----------------------
-- RLS
-- ----------------------
ALTER TABLE api.jobs ENABLE ROW LEVEL SECURITY;

CREATE POLICY "job read policy" ON api.jobs
    FOR SELECT
    USING (
        api.has_permission(auth.uid(), 'job:read', (metadata).workspace)
    );

CREATE POLICY "job create policy" ON api.jobs
    FOR INSERT
    WITH CHECK (
        api.has_permission(auth.uid(), 'job:create', (metadata).workspace)
    );

CREATE POLICY "job update policy" ON api.jobs
    FOR UPDATE
    USING (true)
    WITH CHECK (
        (
            api.has_permission(auth.uid(), 'job:update', (metadata).workspace)
            AND (metadata).deletion_timestamp IS NULL
        )
        OR
        (
            api.has_permission(auth.uid(), 'job:delete', (metadata).workspace)
            AND (metadata).deletion_timestamp IS NOT NULL
        )
    );

CREATE POLICY "job delete policy" ON api.jobs
    FOR DELETE
    USING (
        api.has_permission(auth.uid(), 'job:delete', (metadata).workspace)
    );

-- ----------------------
-- Role grants
-- ----------------------
-- Same scope as endpoint: admin and workspace-user. Separate from the enum
-- migration because new enum values cannot be used in the transaction that adds them.
SELECT api.update_admin_permissions();

CREATE OR REPLACE FUNCTION api.update_workspace_user_permissions()
RETURNS VOID AS $$
DECLARE
    workspace_user_permissions api.permission_action[];
BEGIN
    workspace_user_permissions := ARRAY[
        'workspace:read',
        'endpoint:read',
        'endpoint:create',
        'endpoint:update',
        'endpoint:delete',
        'image_registry:read',
        'image_registry:create',
        'image_registry:update',
        'image_registry:delete',
        'model_registry:read',
        'model_registry:create',
        'model_registry:update',
        'model_registry:delete',
        'model:read',
        'model:push',
        'model:pull',
        'model:delete',
        'engine:read',
        'engine:create',
        'engine:update',
        'engine:delete',
        'cluster:read',
        'cluster:create',
        'cluster:update',
        'cluster:delete',
        'model_catalog:read',
        'model_catalog:create',
        'model_catalog:update',
        'model_catalog:delete',
        'external_endpoint:read',
        'external_endpoint:create',
        'external_endpoint:update',
        'external_endpoint:delete',
        'endpoint:trace-read',
        'external_endpoint:trace-read',
        'model:invoke',
        'job:read',
        'job:create',
        'job:update',
        'job:delete'
    ]::api.permission_action[];

    UPDATE api.roles
    SET spec = ROW((spec).preset_key, workspace_user_permissions)::api.role_spec
    WHERE (metadata).name = 'workspace-user';
END;
$$ LANGUAGE plpgsql;

SELECT api.update_workspace_user_permissions();
