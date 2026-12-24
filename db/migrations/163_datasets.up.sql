-- ----------------------
-- Resource: Dataset (v1)
-- ----------------------
-- A set of requests to send to a model. source_type is 'builtin' (provisioned
-- by the control plane, read-only) or 'access-log' (extracted from the access
-- log by a job).
--
-- The rules below protect the access log. The source route hands request
-- bodies to the job named in status.job_id, scoped by spec, so both have to be
-- out of users' hands here, not only in the API.

CREATE TYPE api.dataset_access_log AS (
    endpoint TEXT,
    start_time TIMESTAMPTZ,
    end_time TIMESTAMPTZ,
    max_requests INTEGER,
    endpoint_type TEXT,
    api_key_id TEXT,
    model TEXT
);

CREATE TYPE api.dataset_spec AS (
    source_type TEXT,
    access_log api.dataset_access_log,
    cancel BOOLEAN
);

CREATE TYPE api.dataset_status AS (
    phase TEXT,
    reason TEXT,
    error_message TEXT,
    last_transition_time TIMESTAMPTZ,
    job_id INTEGER,
    content_sha256 TEXT,
    content_size BIGINT,
    summary JSONB
);

CREATE TABLE api.datasets (
    id SERIAL PRIMARY KEY,
    api_version TEXT NOT NULL,
    kind TEXT NOT NULL,
    metadata api.metadata,
    spec api.dataset_spec,
    status api.dataset_status
);

CREATE TRIGGER update_datasets_update_timestamp
    BEFORE UPDATE ON api.datasets
    FOR EACH ROW
    EXECUTE FUNCTION update_metadata_update_timestamp_column();

CREATE TRIGGER set_datasets_default_timestamp
    BEFORE INSERT ON api.datasets
    FOR EACH ROW
    EXECUTE FUNCTION set_default_metadata_timestamp_column();

CREATE TRIGGER validate_name_on_datasets
    BEFORE INSERT OR UPDATE ON api.datasets
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_metadata_name();

CREATE TRIGGER validate_workspace_on_datasets
    BEFORE INSERT OR UPDATE ON api.datasets
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_metadata_workspace();

CREATE TRIGGER enforce_soft_delete_integrity_datasets
    BEFORE UPDATE ON api.datasets
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_soft_delete();

CREATE UNIQUE INDEX datasets_name_workspace_unique_idx ON api.datasets (((metadata).workspace), ((metadata).name));

-- ----------------------
-- Write rules
-- ----------------------
CREATE OR REPLACE FUNCTION api.dataset_error(p_status INTEGER, p_code TEXT, p_message TEXT, p_hint TEXT)
RETURNS VOID
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE sqlstate 'PGRST'
        USING message = json_build_object('code', p_code, 'message', p_message, 'hint', p_hint)::TEXT,
        detail = json_build_object('status', p_status, 'headers', json_build_object('X-Powered-By', 'Neutree'))::TEXT;
END;
$$;

-- SECURITY DEFINER: api_user cannot use schema auth. Same checks as the access
-- log API.
CREATE OR REPLACE FUNCTION api.can_read_endpoint_traces(p_workspace TEXT)
RETURNS BOOLEAN
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
    SELECT api.has_permission(auth.uid(), 'endpoint:trace-read', p_workspace) IS TRUE;
$$;

CREATE OR REPLACE FUNCTION api.can_read_external_endpoint_traces(p_workspace TEXT)
RETURNS BOOLEAN
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
    SELECT api.has_permission(auth.uid(), 'external_endpoint:trace-read', p_workspace) IS TRUE;
$$;

-- SECURITY INVOKER: current_user tells the control plane from a user. Only
-- service_role is exempt, so any other role is held to the user rules.
CREATE OR REPLACE FUNCTION api.validate_dataset_write()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_user BOOLEAN := current_user <> 'service_role';
    v_log api.dataset_access_log;
    v_spec api.dataset_spec;
BEGIN
    IF v_user AND (
        (TG_OP <> 'INSERT' AND (OLD.spec).source_type = 'builtin')
        OR (TG_OP <> 'DELETE' AND (NEW.spec).source_type = 'builtin')
    ) THEN
        PERFORM api.dataset_error(403, '10373', 'built-in datasets are read-only',
            'Built-in datasets are managed by the control plane');
    END IF;

    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;

    v_spec := NEW.spec;
    v_spec.cancel := COALESCE(v_spec.cancel, FALSE);
    v_log := v_spec.access_log;

    -- Defaults come first, so an update may leave them out as the create did.
    IF v_spec.source_type = 'access-log' AND NOT (v_log IS NULL) THEN
        -- The filters match the access log API: every one is optional.
        v_log.endpoint := NULLIF(v_log.endpoint, '');
        v_log.endpoint_type := NULLIF(v_log.endpoint_type, '');
        v_log.api_key_id := lower(NULLIF(v_log.api_key_id, ''));
        v_log.model := NULLIF(v_log.model, '');
        v_log.max_requests := COALESCE(v_log.max_requests, 1000);

        IF v_log.endpoint IS NOT NULL THEN
            v_log.endpoint_type := COALESCE(v_log.endpoint_type, 'endpoint');
        END IF;

        -- The create may have narrowed an omitted type to Endpoints.
        IF TG_OP = 'UPDATE' AND v_log.endpoint_type IS NULL AND ((OLD.spec).access_log).endpoint_type = 'endpoint' THEN
            v_log.endpoint_type := 'endpoint';
        END IF;

        v_spec.access_log := v_log;
    END IF;

    IF TG_OP = 'UPDATE' THEN
        IF v_user AND to_jsonb(NEW.status) IS DISTINCT FROM to_jsonb(OLD.status) THEN
            PERFORM api.dataset_error(403, '10373', 'dataset status cannot be written',
                'status is managed by the control plane');
        END IF;

        IF NEW.id IS DISTINCT FROM OLD.id
            OR (NEW.metadata).name IS DISTINCT FROM (OLD.metadata).name
            OR (NEW.metadata).workspace IS DISTINCT FROM (OLD.metadata).workspace THEN
            PERFORM api.dataset_error(400, '10372', 'dataset id, name and workspace cannot be changed',
                'Create a new dataset instead');
        END IF;

        IF v_spec.source_type IS DISTINCT FROM (OLD.spec).source_type
            OR v_spec.access_log IS DISTINCT FROM (OLD.spec).access_log THEN
            PERFORM api.dataset_error(400, '10372', 'dataset spec is immutable',
                'Send the complete spec and change only spec.cancel');
        END IF;

        IF (OLD.spec).cancel AND NOT v_spec.cancel THEN
            PERFORM api.dataset_error(400, '10372', 'dataset cancel cannot be revoked',
                'spec.cancel can only change from false to true');
        END IF;

        NEW.spec := v_spec;

        RETURN NEW;
    END IF;

    -- A composite IS NULL when all of its fields are.
    IF v_user AND NOT (NEW.status IS NULL) THEN
        PERFORM api.dataset_error(403, '10373', 'dataset status cannot be written',
            'Remove status from the request');
    END IF;

    -- The id names the build job, and a chosen id could collide with later rows.
    IF v_user THEN
        NEW.id := nextval(pg_get_serial_sequence('api.datasets', 'id'));
    END IF;

    IF v_spec.source_type = 'builtin' THEN
        IF NOT (v_log IS NULL) THEN
            PERFORM api.dataset_error(400, '10370', 'invalid dataset spec',
                'spec.access_log is only for source_type access-log');
        END IF;
    ELSIF v_spec.source_type = 'access-log' THEN
        IF v_log IS NULL THEN
            PERFORM api.dataset_error(400, '10370', 'invalid dataset spec', 'spec.access_log is required');
        END IF;

        IF v_log.endpoint_type NOT IN ('endpoint', 'external-endpoint') THEN
            PERFORM api.dataset_error(400, '10370', 'invalid dataset spec',
                'spec.access_log.endpoint_type must be endpoint or external-endpoint');
        END IF;

        IF v_log.api_key_id !~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN
            PERFORM api.dataset_error(400, '10370', 'invalid dataset spec', 'spec.access_log.api_key_id must be a UUID');
        END IF;

        IF v_log.start_time IS NULL OR v_log.end_time IS NULL THEN
            PERFORM api.dataset_error(400, '10370', 'invalid dataset spec',
                'spec.access_log.start_time and end_time are required');
        END IF;

        IF NOT (isfinite(v_log.start_time) AND isfinite(v_log.end_time)) OR v_log.start_time >= v_log.end_time THEN
            PERFORM api.dataset_error(400, '10370', 'invalid dataset spec',
                'spec.access_log.start_time must be before end_time');
        END IF;

        IF v_log.max_requests NOT BETWEEN 1 AND 5000 THEN
            PERFORM api.dataset_error(400, '10370', 'invalid dataset spec',
                'spec.access_log.max_requests must be between 1 and 5000');
        END IF;

        IF v_user AND NOT api.can_read_endpoint_traces((NEW.metadata).workspace) THEN
            PERFORM api.dataset_error(403, '10371', 'creating a dataset from the access log requires endpoint:trace-read',
                'Ask an administrator for endpoint:trace-read in this workspace');
        END IF;

        -- Without external_endpoint:trace-read the access log shows Endpoints
        -- only, so the dataset gets the same scope.
        IF v_user AND NOT api.can_read_external_endpoint_traces((NEW.metadata).workspace) THEN
            IF v_log.endpoint_type = 'external-endpoint' THEN
                PERFORM api.dataset_error(403, '10371',
                    'creating a dataset from external endpoints requires external_endpoint:trace-read',
                    'Ask an administrator for external_endpoint:trace-read in this workspace');
            END IF;

            v_log.endpoint_type := 'endpoint';
        END IF;

        v_spec.access_log := v_log;
    ELSE
        PERFORM api.dataset_error(400, '10370', 'invalid dataset spec', 'spec.source_type must be access-log');
    END IF;

    NEW.spec := v_spec;

    RETURN NEW;
END;
$$;

-- BEFORE triggers run in name order: this one after the name and workspace checks.
CREATE TRIGGER validate_write_on_datasets
    BEFORE INSERT OR UPDATE OR DELETE ON api.datasets
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_dataset_write();

-- ----------------------
-- RLS
-- ----------------------
ALTER TABLE api.datasets ENABLE ROW LEVEL SECURITY;

CREATE POLICY "dataset read policy" ON api.datasets
    FOR SELECT
    USING (
        api.has_permission(auth.uid(), 'dataset:read', (metadata).workspace)
    );

CREATE POLICY "dataset create policy" ON api.datasets
    FOR INSERT
    WITH CHECK (
        api.has_permission(auth.uid(), 'dataset:create', (metadata).workspace)
    );

CREATE POLICY "dataset update policy" ON api.datasets
    FOR UPDATE
    USING (true)
    WITH CHECK (
        (
            api.has_permission(auth.uid(), 'dataset:update', (metadata).workspace)
            AND (metadata).deletion_timestamp IS NULL
        )
        OR
        (
            api.has_permission(auth.uid(), 'dataset:delete', (metadata).workspace)
            AND (metadata).deletion_timestamp IS NOT NULL
        )
    );

CREATE POLICY "dataset delete policy" ON api.datasets
    FOR DELETE
    USING (
        api.has_permission(auth.uid(), 'dataset:delete', (metadata).workspace)
    );

-- ----------------------
-- Dataset contents
-- ----------------------
-- The zstd-compressed JSONL of an extracted dataset, written once. Built-in
-- content is compiled into neutree-api instead. No policy: service_role only.

CREATE TABLE api.dataset_contents (
    dataset_id INTEGER PRIMARY KEY REFERENCES api.datasets(id) ON DELETE CASCADE,
    size BIGINT NOT NULL,
    sha256 TEXT NOT NULL,
    data BYTEA NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Already compressed. EXTERNAL also lets substring() read only the chunks it needs.
ALTER TABLE api.dataset_contents ALTER COLUMN data SET STORAGE EXTERNAL;

ALTER TABLE api.dataset_contents ENABLE ROW LEVEL SECURITY;

-- read_dataset_content returns one part of the content as base64, empty past
-- the end and NULL when the dataset has none.
CREATE OR REPLACE FUNCTION api.read_dataset_content(p_dataset_id INTEGER, p_offset INTEGER, p_length INTEGER)
RETURNS TEXT
LANGUAGE sql
STABLE
AS $$
    SELECT encode(substring(data FROM p_offset + 1 FOR p_length), 'base64')
    FROM api.dataset_contents
    WHERE dataset_id = p_dataset_id;
$$;

REVOKE ALL ON FUNCTION api.read_dataset_content(INTEGER, INTEGER, INTEGER) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION api.read_dataset_content(INTEGER, INTEGER, INTEGER) TO service_role;

-- ----------------------
-- Role grants
-- ----------------------
-- Same scope as endpoint: admin and workspace-user.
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
        'job:delete',
        'dataset:read',
        'dataset:create',
        'dataset:update',
        'dataset:delete'
    ]::api.permission_action[];

    UPDATE api.roles
    SET spec = ROW((spec).preset_key, workspace_user_permissions)::api.role_spec
    WHERE (metadata).name = 'workspace-user';
END;
$$ LANGUAGE plpgsql;

SELECT api.update_workspace_user_permissions();
