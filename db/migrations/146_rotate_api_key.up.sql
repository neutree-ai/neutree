-- API key rotation: replace a key's secret value while the key itself (id,
-- name, limits, owner, usage) stays.

-- The payload gains a leading 8-byte random nonce, so regenerating the value of
-- the same key yields a different value. In front, the nonce changes every
-- AES-CBC block (the IV is all zero). Body otherwise that of 012.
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

    -- nonce (8) + user_id (16) + key_id (16) + expires_at (8, big-endian) = 48 bytes
    payload_binary := public.gen_random_bytes(8) ||
                      decode(replace(p_user_id::text, '-', ''), 'hex') ||
                      decode(replace(p_key_id::text, '-', ''), 'hex') ||
                      substring(int8send(expires_at), 1, 8);

    encrypted_payload := public.encrypt(payload_binary, jwt_secret::bytea, 'aes');

    signature := substring(public.hmac(encrypted_payload, jwt_secret::bytea, 'sha256'), 1, 16);

    key_value := 'sk_' ||
                rtrim(translate(replace(encode(encrypted_payload || signature, 'base64'), E'\n', ''), '+/', '-_'), '=');

    RETURN key_value;
END;
$$ LANGUAGE plpgsql;

-- status.sk_value changes only through api.rotate_api_key. Without this, any
-- caller allowed to update the key could set a value of their choosing, and a
-- writer holding a stale copy of the row could put a rotated-out value back.
CREATE OR REPLACE FUNCTION api.api_keys_guard_sk_value()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF (OLD.status).sk_value IS DISTINCT FROM (NEW.status).sk_value
       AND current_setting('neutree.rotating_api_key', true) IS DISTINCT FROM OLD.id::text THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10334","message": "status.sk_value of an API key cannot be updated","hint": "Call rpc/rotate_api_key to replace the value of an API key"}',
                  detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER api_keys_guard_sk_value
    BEFORE UPDATE ON api.api_keys
    FOR EACH ROW
    EXECUTE FUNCTION api.api_keys_guard_sk_value();

-- Replaces the value of the API key p_id and returns the new value; the old
-- value stops working at once. Allowed to whoever may update the key.
CREATE OR REPLACE FUNCTION api.rotate_api_key(p_id UUID)
RETURNS TEXT
SECURITY DEFINER LANGUAGE plpgsql AS $$
DECLARE
    v_key api.api_keys;
    v_status api.api_key_status;
    v_expires_at BIGINT;
    v_expires_in INTEGER;
    v_raw BYTEA;
    v_plain BYTEA;
    v_value TEXT;
BEGIN
    SELECT * INTO v_key
    FROM api.api_keys
    WHERE id = p_id
      AND api.can_act_on_api_key(user_id, service_account_id, 'service_account:update')
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'API key not found or permission denied' USING ERRCODE = '42501';
    END IF;

    -- A key being deleted is on its way out of the gateway; a new value would
    -- only race the controller's revocation.
    IF (v_key.metadata).deletion_timestamp IS NOT NULL THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10335","message": "an API key that is being deleted cannot be rotated","hint": "Create a new API key"}',
                  detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    -- The new value keeps the expiry sealed in the current one, the expiry the
    -- control plane enforces. It is the last 8 bytes of either payload layout.
    BEGIN
        v_raw := decode(
            translate(substr((v_key.status).sk_value, 4), '-_', '+/')
                || repeat('=', (4 - length(substr((v_key.status).sk_value, 4)) % 4) % 4),
            'base64');
        v_plain := public.decrypt(
            substring(v_raw FROM 1 FOR length(v_raw) - 16),
            current_setting('app.settings.jwt_secret', true)::bytea, 'aes');
        v_expires_at := ('x' || encode(substring(v_plain FROM length(v_plain) - 7 FOR 8), 'hex'))::bit(64)::bigint;
    EXCEPTION WHEN OTHERS THEN
        RAISE EXCEPTION 'API key % has a value that cannot be read; create a new API key', v_key.id;
    END;

    IF v_expires_at <> 0 THEN
        v_expires_in := v_expires_at - extract(epoch from now())::bigint;
        IF v_expires_in <= 0 THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10336","message": "an expired API key cannot be rotated","hint": "Create a new API key"}',
                      detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;
    END IF;

    v_value := api.generate_api_key(COALESCE(v_key.user_id, v_key.service_account_id), v_key.id, v_expires_in);

    v_status := v_key.status;
    v_status.sk_value := v_value;

    PERFORM set_config('neutree.rotating_api_key', v_key.id::text, true);
    UPDATE api.api_keys SET status = v_status WHERE id = v_key.id;
    PERFORM set_config('neutree.rotating_api_key', '', true);

    RETURN v_value;
END;
$$;
