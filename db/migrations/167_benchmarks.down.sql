-- Take benchmark:* out of every role; the enum values themselves stay
-- (see the benchmark_permission down migration).
UPDATE api.roles
SET spec = ROW(
    (spec).preset_key,
    ARRAY(
        SELECT p
        FROM unnest((spec).permissions) AS p
        WHERE p::text NOT LIKE 'benchmark:%'
    )::api.permission_action[]
)::api.role_spec
WHERE EXISTS (
    SELECT 1 FROM unnest((spec).permissions) AS p WHERE p::text LIKE 'benchmark:%'
);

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

DROP TABLE IF EXISTS api.benchmarks;
DROP FUNCTION IF EXISTS api.validate_benchmark_write();
DROP FUNCTION IF EXISTS api.active_benchmark(TEXT, TEXT);
DROP FUNCTION IF EXISTS api.check_benchmark_input(TEXT, TEXT, TEXT);

DROP TYPE IF EXISTS api.benchmark_status;
DROP TYPE IF EXISTS api.benchmark_spec;
DROP TYPE IF EXISTS api.benchmark_level;
