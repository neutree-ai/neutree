DROP FUNCTION IF EXISTS api.upsert_gateway_config_entry(TEXT, TEXT, JSONB);
DROP FUNCTION IF EXISTS api.delete_gateway_config_entry(TEXT, TEXT);
DROP TABLE IF EXISTS neutree_gateway.config_entries;
REVOKE USAGE ON SCHEMA neutree_gateway FROM service_role, neutree_gateway_reader;
REVOKE neutree_gateway_reader FROM CURRENT_USER;
DROP ROLE IF EXISTS neutree_gateway_reader;
