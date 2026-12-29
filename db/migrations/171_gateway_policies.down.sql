DROP FUNCTION api.reconcile_gateway_policy(TEXT, TEXT, TEXT, TEXT, TEXT, JSONB, JSONB);
DROP FUNCTION api.upsert_gateway_policy(TEXT, TEXT, TEXT, TEXT, TEXT, JSONB, JSONB);
DROP FUNCTION api.delete_gateway_policy(TEXT, TEXT, TEXT, TEXT, TEXT);
DROP FUNCTION api.delete_workspace_gateway_policies(TEXT);
DROP TABLE api.gateway_policies;
DELETE FROM neutree_gateway.config_entries WHERE resource = 'policy';

UPDATE api.roles
SET spec = ROW((spec).preset_key, array_remove(array_remove((spec).permissions,
    'gateway_policy:read'::api.permission_action), 'gateway_policy:write'::api.permission_action))::api.role_spec
WHERE (spec).permissions && ARRAY['gateway_policy:read', 'gateway_policy:write']::api.permission_action[];
