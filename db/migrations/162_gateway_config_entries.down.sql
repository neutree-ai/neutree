DROP FUNCTION IF EXISTS api.upsert_gateway_config_entry(TEXT, TEXT, JSONB);
DROP FUNCTION IF EXISTS api.delete_gateway_config_entry(TEXT, TEXT);
DROP TABLE IF EXISTS neutree_gateway.config_entries;
