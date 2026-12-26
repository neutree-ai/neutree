-- ------------------------
-- Resource: Benchmark (v1)
-- ------------------------
-- One measurement of an endpoint with the requests of a dataset, at one or
-- more concurrencies.
--
-- The rules below protect the gateway key of a benchmark. neutree-api hands it
-- to the job named in status.job_id, so status and id have to be out of users'
-- hands here, not only in the API.

CREATE TYPE api.benchmark_level AS (
    concurrency INTEGER,
    requests INTEGER
);

CREATE TYPE api.benchmark_spec AS (
    endpoint TEXT,
    dataset TEXT,
    levels api.benchmark_level[],
    level_timeout_seconds INTEGER,
    cancel BOOLEAN
);

CREATE TYPE api.benchmark_status AS (
    phase TEXT,
    reason TEXT,
    error_message TEXT,
    last_transition_time TIMESTAMPTZ,
    start_time TIMESTAMPTZ,
    completion_time TIMESTAMPTZ,
    job_id INTEGER,
    target JSONB,
    dataset JSONB,
    levels JSONB
);

CREATE TABLE api.benchmarks (
    id SERIAL PRIMARY KEY,
    api_version TEXT NOT NULL,
    kind TEXT NOT NULL,
    metadata api.metadata,
    spec api.benchmark_spec,
    status api.benchmark_status
);

CREATE TRIGGER update_benchmarks_update_timestamp
    BEFORE UPDATE ON api.benchmarks
    FOR EACH ROW
    EXECUTE FUNCTION update_metadata_update_timestamp_column();

CREATE TRIGGER set_benchmarks_default_timestamp
    BEFORE INSERT ON api.benchmarks
    FOR EACH ROW
    EXECUTE FUNCTION set_default_metadata_timestamp_column();

CREATE TRIGGER validate_name_on_benchmarks
    BEFORE INSERT OR UPDATE ON api.benchmarks
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_metadata_name();

CREATE TRIGGER validate_workspace_on_benchmarks
    BEFORE INSERT OR UPDATE ON api.benchmarks
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_metadata_workspace();

CREATE TRIGGER enforce_soft_delete_integrity_benchmarks
    BEFORE UPDATE ON api.benchmarks
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_soft_delete();

CREATE UNIQUE INDEX benchmarks_name_workspace_unique_idx ON api.benchmarks (((metadata).workspace), ((metadata).name));

-- Two benchmarks of one endpoint would measure each other. The insert trigger
-- reports this as 10384; the index is the guarantee.
CREATE UNIQUE INDEX benchmarks_active_endpoint_unique_idx ON api.benchmarks (((metadata).workspace), ((spec).endpoint))
    WHERE (status).phase IS NULL OR (status).phase IN ('Pending', 'Running');

-- ----------------------
-- Write rules
-- ----------------------
-- Checks what the calling user may benchmark. Returns NULL or the error code.
-- SECURITY DEFINER: api_user cannot use schema auth, and a missing read
-- permission has to look the same as a missing object.
CREATE OR REPLACE FUNCTION api.check_benchmark_input(p_workspace TEXT, p_endpoint TEXT, p_dataset TEXT)
RETURNS TEXT
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_model TEXT;
BEGIN
    -- The gateway serves an endpoint without a task as text generation.
    SELECT (e.status).served_models[1] INTO v_model
    FROM api.endpoints e
    WHERE (e.metadata).workspace = p_workspace
      AND (e.metadata).name = p_endpoint
      AND (e.metadata).deletion_timestamp IS NULL
      AND (e.status).phase = 'Running'
      AND COALESCE(((e.spec).model).task, '') IN ('', 'text-generation');

    IF COALESCE(v_model, '') = '' OR api.has_permission(auth.uid(), 'endpoint:read', p_workspace) IS NOT TRUE THEN
        RETURN '10381';
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM api.list_invokable_models(p_workspace) m
        WHERE m.type = 'internal' AND m.endpoint_name = p_endpoint AND m.model = v_model
    ) THEN
        RETURN '10382';
    END IF;

    IF api.has_permission(auth.uid(), 'dataset:read', p_workspace) IS NOT TRUE OR NOT EXISTS (
        SELECT 1 FROM api.datasets d
        WHERE (d.metadata).workspace = p_workspace
          AND (d.metadata).name = p_dataset
          AND (d.metadata).deletion_timestamp IS NULL
          AND (d.status).phase = 'Ready'
    ) THEN
        RETURN '10383';
    END IF;

    RETURN NULL;
END;
$$;

-- The name of the unfinished benchmark of an endpoint. SECURITY DEFINER: a
-- user with benchmark:create and without benchmark:read is told too.
CREATE OR REPLACE FUNCTION api.active_benchmark(p_workspace TEXT, p_endpoint TEXT)
RETURNS TEXT
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
    SELECT (b.metadata).name
    FROM api.benchmarks b
    WHERE (b.metadata).workspace = p_workspace
      AND (b.spec).endpoint = p_endpoint
      AND ((b.status).phase IS NULL OR (b.status).phase IN ('Pending', 'Running'))
      AND (auth.uid() IS NULL OR api.has_permission(auth.uid(), 'benchmark:create', p_workspace));
$$;

REVOKE ALL ON FUNCTION api.check_benchmark_input(TEXT, TEXT, TEXT) FROM PUBLIC, anonymous;
GRANT EXECUTE ON FUNCTION api.check_benchmark_input(TEXT, TEXT, TEXT) TO api_user, service_role;
REVOKE ALL ON FUNCTION api.active_benchmark(TEXT, TEXT) FROM PUBLIC, anonymous;
GRANT EXECUTE ON FUNCTION api.active_benchmark(TEXT, TEXT) TO api_user, service_role;

-- SECURITY INVOKER: current_user tells the control plane from a user. Only
-- service_role is exempt, so any other role is held to the user rules.
CREATE OR REPLACE FUNCTION api.validate_benchmark_write()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
DECLARE
    v_user BOOLEAN := current_user <> 'service_role';
    v_workspace TEXT := (NEW.metadata).workspace;
    v_spec api.benchmark_spec := NEW.spec;
    v_level api.benchmark_level;
    v_levels api.benchmark_level[] := '{}';
    v_previous INTEGER := 0;
    v_total INTEGER := 0;
    v_problem TEXT;
BEGIN
    -- Defaults come first, so an update may leave them out as the create did.
    v_spec.cancel := COALESCE(v_spec.cancel, FALSE);
    v_spec.level_timeout_seconds := COALESCE(v_spec.level_timeout_seconds, 1800);

    FOREACH v_level IN ARRAY COALESCE(v_spec.levels, '{}') LOOP
        -- numeric: an out-of-range concurrency must not overflow here.
        v_level.requests := COALESCE(v_level.requests, LEAST(GREATEST(v_level.concurrency::NUMERIC * 10, 20), 5001));
        v_levels := v_levels || v_level;
    END LOOP;

    v_spec.levels := v_levels;

    IF TG_OP = 'UPDATE' THEN
        IF v_user AND to_jsonb(NEW.status) IS DISTINCT FROM to_jsonb(OLD.status) THEN
            PERFORM api.dataset_error(403, '10386', 'benchmark status cannot be written',
                'status is managed by the control plane');
        END IF;

        IF NEW.id IS DISTINCT FROM OLD.id
            OR (NEW.metadata).name IS DISTINCT FROM (OLD.metadata).name
            OR v_workspace IS DISTINCT FROM (OLD.metadata).workspace THEN
            PERFORM api.dataset_error(400, '10385', 'benchmark id, name and workspace cannot be changed',
                'Create a new benchmark instead');
        END IF;

        IF v_spec.endpoint IS DISTINCT FROM (OLD.spec).endpoint
            OR v_spec.dataset IS DISTINCT FROM (OLD.spec).dataset
            OR v_spec.levels IS DISTINCT FROM (OLD.spec).levels
            OR v_spec.level_timeout_seconds IS DISTINCT FROM (OLD.spec).level_timeout_seconds THEN
            PERFORM api.dataset_error(400, '10385', 'benchmark spec is immutable',
                'Send the complete spec and change only spec.cancel');
        END IF;

        IF (OLD.spec).cancel AND NOT v_spec.cancel THEN
            PERFORM api.dataset_error(400, '10385', 'benchmark cancel cannot be revoked',
                'spec.cancel can only change from false to true');
        END IF;

        NEW.spec := v_spec;

        RETURN NEW;
    END IF;

    -- A composite IS NULL when all of its fields are.
    IF v_user AND NOT (NEW.status IS NULL) THEN
        PERFORM api.dataset_error(403, '10386', 'benchmark status cannot be written',
            'Remove status from the request');
    END IF;

    -- The id names the job and the gateway identity, and a chosen id could
    -- collide with later rows.
    IF v_user THEN
        NEW.id := nextval(pg_get_serial_sequence('api.benchmarks', 'id'));
    END IF;

    -- The hint of 10380 is the field name only; the UI shows it.
    IF COALESCE(v_spec.endpoint, '') = '' THEN
        PERFORM api.dataset_error(400, '10380',
            'spec.endpoint is required', 'spec.endpoint');
    END IF;

    IF COALESCE(v_spec.dataset, '') = '' THEN
        PERFORM api.dataset_error(400, '10380',
            'spec.dataset is required', 'spec.dataset');
    END IF;

    IF cardinality(v_levels) NOT BETWEEN 1 AND 10 THEN
        PERFORM api.dataset_error(400, '10380',
            'spec.levels must have 1 to 10 levels', 'spec.levels');
    END IF;

    FOREACH v_level IN ARRAY v_levels LOOP
        IF v_level.concurrency IS NULL OR v_level.concurrency NOT BETWEEN 1 AND 500 THEN
            PERFORM api.dataset_error(400, '10380',
                'spec.levels[].concurrency must be between 1 and 500', 'spec.levels[].concurrency');
        END IF;

        IF v_level.concurrency <= v_previous THEN
            PERFORM api.dataset_error(400, '10380',
                'spec.levels[].concurrency must increase from level to level', 'spec.levels[].concurrency');
        END IF;

        IF v_level.requests NOT BETWEEN v_level.concurrency AND 5000 THEN
            PERFORM api.dataset_error(400, '10380',
                'spec.levels[].requests must be between the concurrency and 5000', 'spec.levels[].requests');
        END IF;

        v_previous := v_level.concurrency;
        v_total := v_total + v_level.requests;
    END LOOP;

    IF v_total > 20000 THEN
        PERFORM api.dataset_error(400, '10380',
            'spec.levels[].requests must not add up to more than 20000', 'spec.levels[].requests');
    END IF;

    IF v_spec.level_timeout_seconds NOT BETWEEN 60 AND 14400 THEN
        PERFORM api.dataset_error(400, '10380',
            'spec.level_timeout_seconds must be between 60 and 14400', 'spec.level_timeout_seconds');
    END IF;

    IF v_user THEN
        v_problem := api.check_benchmark_input(v_workspace, v_spec.endpoint, v_spec.dataset);

        IF v_problem = '10381' THEN
            PERFORM api.dataset_error(400, v_problem, 'the endpoint cannot be benchmarked',
                'spec.endpoint must name a running text generation endpoint of this workspace');
        ELSIF v_problem = '10382' THEN
            PERFORM api.dataset_error(403, v_problem, 'you cannot call the model of this endpoint',
                'Ask an administrator for access to the model');
        ELSIF v_problem = '10383' THEN
            PERFORM api.dataset_error(400, v_problem, 'the dataset cannot be used',
                'spec.dataset must name a Ready dataset of this workspace');
        END IF;
    END IF;

    -- Concurrent creates wait here, so the later one sees the earlier one's row.
    PERFORM pg_advisory_xact_lock(hashtextextended('benchmark/' || v_workspace || '/' || v_spec.endpoint, 0));
    v_problem := api.active_benchmark(v_workspace, v_spec.endpoint);

    IF v_problem IS NOT NULL THEN
        PERFORM api.dataset_error(409, '10384', 'this endpoint already has an unfinished benchmark', v_problem);
    END IF;

    NEW.spec := v_spec;

    RETURN NEW;
END;
$$;

-- BEFORE triggers run in name order: this one after the name and workspace checks.
CREATE TRIGGER validate_write_on_benchmarks
    BEFORE INSERT OR UPDATE ON api.benchmarks
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_benchmark_write();

-- ----------------------
-- RLS
-- ----------------------
ALTER TABLE api.benchmarks ENABLE ROW LEVEL SECURITY;

CREATE POLICY "benchmark read policy" ON api.benchmarks
    FOR SELECT
    USING (
        api.has_permission(auth.uid(), 'benchmark:read', (metadata).workspace)
    );

CREATE POLICY "benchmark create policy" ON api.benchmarks
    FOR INSERT
    WITH CHECK (
        api.has_permission(auth.uid(), 'benchmark:create', (metadata).workspace)
    );

CREATE POLICY "benchmark update policy" ON api.benchmarks
    FOR UPDATE
    USING (true)
    WITH CHECK (
        (
            api.has_permission(auth.uid(), 'benchmark:update', (metadata).workspace)
            AND (metadata).deletion_timestamp IS NULL
        )
        OR
        (
            api.has_permission(auth.uid(), 'benchmark:delete', (metadata).workspace)
            AND (metadata).deletion_timestamp IS NOT NULL
        )
    );

-- No DELETE policy: users soft-delete. Deleting the row of a running benchmark
-- would leave its gateway key behind.

-- ----------------------
-- Role grants
-- ----------------------
-- Same scope as dataset: admin and workspace-user.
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
        'dataset:delete',
        'benchmark:read',
        'benchmark:create',
        'benchmark:update',
        'benchmark:delete'
    ]::api.permission_action[];

    UPDATE api.roles
    SET spec = ROW((spec).preset_key, workspace_user_permissions)::api.role_spec
    WHERE (metadata).name = 'workspace-user';
END;
$$ LANGUAGE plpgsql;

SELECT api.update_workspace_user_permissions();
