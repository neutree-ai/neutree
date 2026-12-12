-- Restore generate_api_key from 012 (40-byte payload, no nonce). Values issued
-- with a nonce stay readable only by a control plane that accepts 48 bytes.

DROP FUNCTION IF EXISTS api.rotate_api_key(UUID);

DROP TRIGGER IF EXISTS api_keys_guard_sk_value ON api.api_keys;
DROP FUNCTION IF EXISTS api.api_keys_guard_sk_value();

CREATE OR REPLACE FUNCTION api.generate_api_key(
    p_user_id UUID,
    p_key_id UUID,
    p_expires_in INTEGER DEFAULT NULL
)
RETURNS TEXT
AS $$
DECLARE
    key_value TEXT;
    payload_binary BYTEA;
    encrypted_payload BYTEA;
    signature BYTEA;
    jwt_secret TEXT;
    expires_at BIGINT;
BEGIN
    jwt_secret := current_setting('app.settings.jwt_secret', true);

    IF jwt_secret IS NULL OR jwt_secret = '' THEN
        RAISE EXCEPTION 'JWT secret not available in app.settings.jwt_secret';
    END IF;

    IF p_expires_in IS NULL THEN
        expires_at := 0;  -- Never expires
    ELSE
        expires_at := extract(epoch from now())::bigint + p_expires_in;
    END IF;

    payload_binary := decode(replace(p_user_id::text, '-', ''), 'hex') ||
                      decode(replace(p_key_id::text, '-', ''), 'hex') ||
                      substring(int8send(expires_at), 1, 8);

    encrypted_payload := public.encrypt(payload_binary, jwt_secret::bytea, 'aes');

    signature := substring(public.hmac(encrypted_payload, jwt_secret::bytea, 'sha256'), 1, 16);

    key_value := 'sk_' ||
                rtrim(translate(replace(encode(encrypted_payload || signature, 'base64'), E'\n', ''), '+/', '-_'), '=');

    RETURN key_value;
END;
$$ LANGUAGE plpgsql;
