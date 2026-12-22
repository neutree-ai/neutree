DROP TRIGGER IF EXISTS billing_disable_on_endpoint_soft_delete ON api.endpoints;
DROP TRIGGER IF EXISTS billing_disable_on_endpoint_delete ON api.endpoints;
DROP TRIGGER IF EXISTS billing_disable_on_external_endpoint_soft_delete ON api.external_endpoints;
DROP TRIGGER IF EXISTS billing_disable_on_external_endpoint_delete ON api.external_endpoints;
DROP FUNCTION IF EXISTS api.billing_disable_deleted_endpoint();

DROP FUNCTION IF EXISTS api.list_price_versions(TEXT, TEXT, TEXT, TEXT);
DROP FUNCTION IF EXISTS api.add_price_version(TEXT, TEXT, TEXT, TEXT, DATE, TEXT, TEXT, NUMERIC, NUMERIC, NUMERIC, NUMERIC, BOOLEAN);
DROP FUNCTION IF EXISTS api.billing_append_version(TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, NUMERIC, NUMERIC, NUMERIC, NUMERIC, DATE, BOOLEAN, UUID);
DROP FUNCTION IF EXISTS api.set_target_metering(TEXT, TEXT, TEXT, TEXT, BOOLEAN);
DROP FUNCTION IF EXISTS api.list_billing_targets(TEXT);
DROP FUNCTION IF EXISTS api.billing_require_manage(TEXT, TEXT, TEXT, TEXT);
DROP FUNCTION IF EXISTS api.billing_require_read(TEXT);
DROP FUNCTION IF EXISTS api.can_read_billing(TEXT);
DROP FUNCTION IF EXISTS api.billing_today();
DROP FUNCTION IF EXISTS api.billing_raise(TEXT, INTEGER, TEXT, TEXT);

DROP TABLE IF EXISTS api.billing_price_versions;
DROP FUNCTION IF EXISTS api.billing_price_versions_append_only();
DROP TABLE IF EXISTS api.billing_metered_targets;

-- The enum value stays (see 149), so take it out of every role, admin included.
UPDATE api.roles
SET spec = ROW((spec).preset_key, array_remove((spec).permissions, 'billing:manage'::api.permission_action))::api.role_spec
WHERE 'billing:manage' = ANY ((spec).permissions);
