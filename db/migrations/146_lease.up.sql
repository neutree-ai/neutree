-- NEU-1010: cross-replica leases for "only one neutree-api replica may do X".
--
-- A table instead of pg_advisory_lock: every PostgREST request runs in its own
-- pooled transaction, so a session-level lock is released (or leaked to another
-- request) as soon as the call returns.
--
-- Not UNLOGGED: an unlogged table is not replicated, so a standby promoted by a
-- failover would come up with every lease gone while the old holders keep
-- working.
--
-- The table lives outside the api schema so PostgREST exposes no REST surface
-- for it and the api schema's default grants to api_user do not apply. The
-- functions below are the only way in, and only service_role may call them.
--
-- A lease is live while expires_at > now(). All times are the database's now();
-- the client clock is never trusted.

BEGIN;

CREATE SCHEMA IF NOT EXISTS neutree_lease;

CREATE TABLE IF NOT EXISTS neutree_lease.leases (
    lease_key TEXT PRIMARY KEY,
    holder TEXT NOT NULL,
    acquired_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    release_requested_at TIMESTAMPTZ
);

CREATE OR REPLACE FUNCTION neutree_lease.check_args(p_key TEXT, p_owner TEXT, p_ttl_ms BIGINT)
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
    IF p_key IS NULL OR p_key = '' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10334","message": "lease key is required","hint": "Pass a non-empty p_key"}',
                  detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF p_owner IS NULL OR p_owner = '' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10334","message": "lease owner is required","hint": "Pass a non-empty p_owner"}',
                  detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF p_ttl_ms IS NULL OR p_ttl_ms <= 0 THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10334","message": "lease ttl must be positive","hint": "Pass p_ttl_ms greater than 0"}',
                  detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;
END;
$$;

-- Takes the lease when it is free or expired; when p_owner already holds it,
-- extends it like a renew. When not acquired, holder/expires_at describe the
-- current holder.
CREATE OR REPLACE FUNCTION api.lease_acquire(p_key TEXT, p_owner TEXT, p_ttl_ms BIGINT)
RETURNS TABLE (acquired BOOLEAN, holder TEXT, expires_at TIMESTAMPTZ, release_requested BOOLEAN)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
#variable_conflict use_column
BEGIN
    PERFORM neutree_lease.check_args(p_key, p_owner, p_ttl_ms);

    -- Re-entry by the live holder keeps acquired_at and a pending release
    -- request; taking over an expired lease starts fresh.
    RETURN QUERY
    WITH taken AS (
    INSERT INTO neutree_lease.leases AS l (lease_key, holder, acquired_at, expires_at)
    VALUES (p_key, p_owner, now(), now() + p_ttl_ms * interval '1 millisecond')
    ON CONFLICT (lease_key) DO UPDATE
    SET holder = EXCLUDED.holder,
        acquired_at = CASE WHEN l.holder = EXCLUDED.holder AND l.expires_at > now()
                           THEN l.acquired_at ELSE EXCLUDED.acquired_at END,
        release_requested_at = CASE WHEN l.holder = EXCLUDED.holder AND l.expires_at > now()
                                    THEN l.release_requested_at ELSE NULL END,
        expires_at = EXCLUDED.expires_at
    WHERE l.expires_at <= now() OR l.holder = EXCLUDED.holder
    RETURNING true, l.holder, l.expires_at, l.release_requested_at IS NOT NULL
    )
    SELECT * FROM taken;

    IF FOUND THEN
        RETURN;
    END IF;

    -- A separate statement: under READ COMMITTED it gets a fresh snapshot, so it
    -- sees a row that a concurrent acquire committed after this call started.
    -- ON CONFLICT has locked that row, so it cannot vanish in between.
    RETURN QUERY
    SELECT false, l.holder, l.expires_at, l.release_requested_at IS NOT NULL
    FROM neutree_lease.leases l
    WHERE l.lease_key = p_key;
END;
$$;

-- Extends a live lease held by p_owner. renewed = false means the lease is
-- expired or held by someone else: the caller has lost it.
CREATE OR REPLACE FUNCTION api.lease_renew(p_key TEXT, p_owner TEXT, p_ttl_ms BIGINT)
RETURNS TABLE (renewed BOOLEAN, expires_at TIMESTAMPTZ, release_requested BOOLEAN)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
#variable_conflict use_column
BEGIN
    PERFORM neutree_lease.check_args(p_key, p_owner, p_ttl_ms);

    RETURN QUERY
    WITH renewed AS (
        UPDATE neutree_lease.leases AS l
        SET expires_at = now() + p_ttl_ms * interval '1 millisecond'
        WHERE l.lease_key = p_key
          AND l.holder = p_owner
          AND l.expires_at > now()
        RETURNING true, l.expires_at, l.release_requested_at IS NOT NULL
    )
    SELECT * FROM renewed;

    IF NOT FOUND THEN
        RETURN QUERY SELECT false, NULL::TIMESTAMPTZ, false;
    END IF;
END;
$$;

-- Deletes the lease only if p_owner holds it. Returns whether a row was deleted.
CREATE OR REPLACE FUNCTION api.lease_release(p_key TEXT, p_owner TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    PERFORM neutree_lease.check_args(p_key, p_owner, 1);

    DELETE FROM neutree_lease.leases l
    WHERE l.lease_key = p_key AND l.holder = p_owner;

    RETURN FOUND;
END;
$$;

-- Asks the live holder to let go; the holder sees it on its next renew.
-- Returns false when there is no live holder to ask.
CREATE OR REPLACE FUNCTION api.lease_request_release(p_key TEXT)
RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    PERFORM neutree_lease.check_args(p_key, '-', 1);

    UPDATE neutree_lease.leases l
    SET release_requested_at = COALESCE(l.release_requested_at, now())
    WHERE l.lease_key = p_key AND l.expires_at > now();

    RETURN FOUND;
END;
$$;

REVOKE ALL ON FUNCTION neutree_lease.check_args(TEXT, TEXT, BIGINT) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.lease_acquire(TEXT, TEXT, BIGINT) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.lease_renew(TEXT, TEXT, BIGINT) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.lease_release(TEXT, TEXT) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.lease_request_release(TEXT) FROM PUBLIC, anonymous, api_user;
GRANT EXECUTE ON FUNCTION api.lease_acquire(TEXT, TEXT, BIGINT) TO service_role;
GRANT EXECUTE ON FUNCTION api.lease_renew(TEXT, TEXT, BIGINT) TO service_role;
GRANT EXECUTE ON FUNCTION api.lease_release(TEXT, TEXT) TO service_role;
GRANT EXECUTE ON FUNCTION api.lease_request_release(TEXT) TO service_role;

COMMIT;
