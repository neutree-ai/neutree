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

CREATE FUNCTION api.upsert_gateway_config_entry(p_resource TEXT, p_key TEXT, p_payload JSONB)
RETURNS VOID LANGUAGE SQL AS $$
    INSERT INTO neutree_gateway.config_entries AS c (resource, key, payload)
    VALUES (p_resource, p_key, p_payload)
    ON CONFLICT (resource, key) DO UPDATE SET payload = EXCLUDED.payload
    WHERE c.payload IS DISTINCT FROM EXCLUDED.payload;
$$;

CREATE FUNCTION api.delete_gateway_config_entry(p_resource TEXT, p_key TEXT)
RETURNS VOID LANGUAGE plpgsql AS $$
BEGIN
    IF NULLIF(p_resource, '') IS NULL OR NULLIF(p_key, '') IS NULL THEN
        RAISE EXCEPTION 'resource and key are required' USING ERRCODE = '22023';
    END IF;

    DELETE FROM neutree_gateway.config_entries WHERE resource = p_resource AND key = p_key;
END;
$$;

REVOKE ALL ON FUNCTION
    api.upsert_gateway_config_entry(TEXT, TEXT, JSONB),
    api.delete_gateway_config_entry(TEXT, TEXT)
FROM PUBLIC, anonymous, api_user;
GRANT EXECUTE ON FUNCTION
    api.upsert_gateway_config_entry(TEXT, TEXT, JSONB),
    api.delete_gateway_config_entry(TEXT, TEXT)
TO service_role;
