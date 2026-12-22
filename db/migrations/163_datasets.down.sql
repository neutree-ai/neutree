-- Take dataset:* out of every role; the enum values themselves stay
-- (see the dataset_permission down migration).
UPDATE api.roles
SET spec = ROW(
    (spec).preset_key,
    ARRAY(
        SELECT p
        FROM unnest((spec).permissions) AS p
        WHERE p::text NOT LIKE 'dataset:%'
    )::api.permission_action[]
)::api.role_spec
WHERE EXISTS (
    SELECT 1 FROM unnest((spec).permissions) AS p WHERE p::text LIKE 'dataset:%'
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
        'job:delete'
    ]::api.permission_action[];

    UPDATE api.roles
    SET spec = ROW((spec).preset_key, workspace_user_permissions)::api.role_spec
    WHERE (metadata).name = 'workspace-user';
END;
$$ LANGUAGE plpgsql;

DROP FUNCTION IF EXISTS api.read_dataset_content(INTEGER, INTEGER, INTEGER);
DROP TABLE IF EXISTS api.dataset_contents;
DROP TABLE IF EXISTS api.datasets;
DROP FUNCTION IF EXISTS api.validate_dataset_write();
DROP FUNCTION IF EXISTS api.can_read_external_endpoint_traces(TEXT);
DROP FUNCTION IF EXISTS api.can_read_endpoint_traces(TEXT);
DROP FUNCTION IF EXISTS api.dataset_error(INTEGER, TEXT, TEXT, TEXT);

DROP TYPE IF EXISTS api.dataset_status;
DROP TYPE IF EXISTS api.dataset_spec;
DROP TYPE IF EXISTS api.dataset_access_log;
