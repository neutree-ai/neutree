CREATE SCHEMA IF NOT EXISTS neutree_gateway;

CREATE TABLE neutree_gateway.config_entries (
    resource TEXT NOT NULL CHECK (resource <> ''),
    key TEXT NOT NULL CHECK (key <> ''),
    payload JSONB NOT NULL CHECK (jsonb_typeof(payload) = 'object'),
    PRIMARY KEY (resource, key)
);

GRANT USAGE ON SCHEMA neutree_gateway TO service_role, kong_admin;
GRANT SELECT, INSERT, UPDATE, DELETE ON neutree_gateway.config_entries TO service_role;
GRANT SELECT ON neutree_gateway.config_entries TO kong_admin;

CREATE FUNCTION api.set_gateway_config_entry(p_resource TEXT, p_key TEXT, p_payload JSONB)
RETURNS VOID LANGUAGE plpgsql AS $$
BEGIN
    IF p_payload IS NULL OR jsonb_typeof(p_payload) = 'null' THEN
        DELETE FROM neutree_gateway.config_entries WHERE resource = p_resource AND key = p_key;
        RETURN;
    END IF;

    INSERT INTO neutree_gateway.config_entries AS c (resource, key, payload)
    VALUES (p_resource, p_key, p_payload)
    ON CONFLICT (resource, key) DO UPDATE SET payload = EXCLUDED.payload
    WHERE c.payload IS DISTINCT FROM EXCLUDED.payload;
END;
$$;

REVOKE ALL ON FUNCTION api.set_gateway_config_entry(TEXT, TEXT, JSONB) FROM PUBLIC, anonymous, api_user;
GRANT EXECUTE ON FUNCTION api.set_gateway_config_entry(TEXT, TEXT, JSONB) TO service_role;
