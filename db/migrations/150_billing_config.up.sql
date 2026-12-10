-- Billing configuration: which targets are metered, and their price versions.
-- A target is (workspace, endpoint_type, endpoint_name, model), matched by
-- name, so the configuration outlives an endpoint that is deleted and
-- recreated under the same name. Both tables are reached only through the
-- RPCs below.

-- ----------------------
-- Permission
-- ----------------------

SELECT api.update_admin_permissions();

UPDATE api.roles
SET spec = ROW((spec).preset_key, (spec).permissions || 'billing:manage'::api.permission_action)::api.role_spec
WHERE (metadata).name = 'workspace-admin'
  AND NOT ('billing:manage' = ANY ((spec).permissions));

-- ----------------------
-- Tables
-- ----------------------

-- Only targets switched at least once have a row; no row means not metered.
CREATE TABLE api.billing_metered_targets (
    workspace TEXT NOT NULL,
    endpoint_type TEXT NOT NULL CHECK (endpoint_type IN ('endpoint', 'external-endpoint')),
    endpoint_name TEXT NOT NULL CHECK (btrim(endpoint_name) <> ''),
    -- May be empty: the ledger records '' when a request named no model.
    model TEXT NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT FALSE,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by UUID,
    PRIMARY KEY (workspace, endpoint_type, endpoint_name, model)
);

-- Append-only. Prices are per million tokens. A disabled version only
-- marks the date pricing stops, so it carries no currency, mode or price.
-- version counts from 1 within a target and is what users see; seq is only
-- the row key.
CREATE TABLE api.billing_price_versions (
    seq BIGSERIAL PRIMARY KEY,
    workspace TEXT NOT NULL,
    endpoint_type TEXT NOT NULL,
    endpoint_name TEXT NOT NULL,
    model TEXT NOT NULL,
    version INT NOT NULL CHECK (version >= 1),
    currency TEXT CHECK (currency ~ '^[A-Z]{3}$'),
    mode TEXT CHECK (mode IN ('unified', 'split')),
    unified NUMERIC,
    input NUMERIC,
    output NUMERIC,
    cache_read NUMERIC,
    effective_from DATE NOT NULL,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    created_by UUID,
    FOREIGN KEY (workspace, endpoint_type, endpoint_name, model)
        REFERENCES api.billing_metered_targets (workspace, endpoint_type, endpoint_name, model),
    CONSTRAINT billing_price_versions_target_version_key
        UNIQUE (workspace, endpoint_type, endpoint_name, model, version),
    CONSTRAINT billing_price_versions_mode_fields CHECK (
        CASE
            WHEN NOT enabled THEN currency IS NULL AND mode IS NULL
                AND unified IS NULL AND input IS NULL AND output IS NULL AND cache_read IS NULL
            WHEN mode = 'unified' THEN currency IS NOT NULL
                AND unified IS NOT NULL AND input IS NULL AND output IS NULL AND cache_read IS NULL
            WHEN mode = 'split' THEN currency IS NOT NULL
                AND unified IS NULL AND input IS NOT NULL AND output IS NOT NULL
            ELSE FALSE
        END),
    -- NUMERIC accepts NaN and Infinity, and NaN sorts above every number.
    CONSTRAINT billing_price_versions_finite_non_negative CHECK (
        COALESCE(unified >= 0 AND unified NOT IN ('NaN', 'Infinity'), TRUE)
        AND COALESCE(input >= 0 AND input NOT IN ('NaN', 'Infinity'), TRUE)
        AND COALESCE(output >= 0 AND output NOT IN ('NaN', 'Infinity'), TRUE)
        AND COALESCE(cache_read >= 0 AND cache_read NOT IN ('NaN', 'Infinity'), TRUE))
);

CREATE INDEX billing_price_versions_target_idx ON api.billing_price_versions
    (workspace, endpoint_type, endpoint_name, model, effective_from DESC, version DESC);

ALTER TABLE api.billing_metered_targets ENABLE ROW LEVEL SECURITY;
ALTER TABLE api.billing_price_versions ENABLE ROW LEVEL SECURITY;

CREATE POLICY "No direct access to metered targets" ON api.billing_metered_targets
    USING (false);
CREATE POLICY "No direct access to price versions" ON api.billing_price_versions
    USING (false);

-- ----------------------
-- Helpers
-- ----------------------

-- Errors in the {code, message, hint} shape PostgREST passes through.
CREATE OR REPLACE FUNCTION api.billing_raise(p_code TEXT, p_status INTEGER, p_message TEXT, p_hint TEXT)
RETURNS VOID
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE sqlstate 'PGRST'
        USING message = json_build_object('code', p_code, 'message', p_message, 'hint', p_hint)::text,
              detail = json_build_object('status', p_status, 'headers', json_build_object('X-Powered-By', 'Neutree'))::text;
END;
$$;

-- The day effective_from is cut in. The ledger's usage_date is the day of
-- created_at in the session time zone, and its writers never change that
-- zone; reset_val is that zone even when a caller sets another for its
-- request (PostgREST's Prefer: timezone). Also an RPC: the UI's "today" and
-- "tomorrow" buttons must use this date, not the browser's.
CREATE OR REPLACE FUNCTION api.billing_today()
RETURNS DATE
LANGUAGE sql
STABLE
SET search_path = pg_catalog
AS $$
    SELECT (now() AT TIME ZONE (SELECT s.reset_val FROM pg_catalog.pg_settings s WHERE s.name = 'TimeZone'))::date;
$$;

-- has_permission may ignore the workspace; the RPCs filter by it themselves.
CREATE OR REPLACE FUNCTION api.can_read_billing(p_workspace TEXT)
RETURNS BOOLEAN
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
    SELECT auth.uid() IS NOT NULL AND (
        api.has_permission(auth.uid(), 'billing:manage', p_workspace) IS TRUE
        OR api.has_permission(auth.uid(), 'workspace:usage-read', p_workspace) IS TRUE
        -- Team and OrgUnit usage readers see costs, so they see prices.
        OR api.has_permission_in_any_scope(auth.uid(), 'team_usage:read') IS TRUE
        OR api.has_permission_in_any_scope(auth.uid(), 'org_unit:usage-read') IS TRUE);
$$;

CREATE OR REPLACE FUNCTION api.billing_require_read(p_workspace TEXT)
RETURNS VOID
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    IF api.can_read_billing(p_workspace) IS NOT TRUE THEN
        PERFORM api.billing_raise('10350', 403, 'permission denied: reading billing configuration',
            'Requires billing:manage or a usage read permission (workspace:usage-read, team_usage:read, org_unit:usage-read)');
    END IF;
END;
$$;

-- Validates the target key and the caller's billing:manage for a write.
CREATE OR REPLACE FUNCTION api.billing_require_manage(
    p_workspace TEXT,
    p_endpoint_type TEXT,
    p_endpoint_name TEXT,
    p_model TEXT
)
RETURNS VOID
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    IF auth.uid() IS NULL OR api.has_permission(auth.uid(), 'billing:manage', p_workspace) IS NOT TRUE THEN
        PERFORM api.billing_raise('10350', 403, 'permission denied: billing:manage is required',
            'Ask an administrator for billing:manage in this workspace');
    END IF;

    IF NOT EXISTS (
        SELECT 1 FROM api.workspaces w
        WHERE (w.metadata).name = p_workspace
          AND (w.metadata).deletion_timestamp IS NULL
    ) THEN
        PERFORM api.billing_raise('10355', 400, format('workspace %s does not exist', COALESCE(p_workspace, '(null)')),
            'Pass the name of an existing workspace');
    END IF;

    IF p_endpoint_type IS NULL OR p_endpoint_type NOT IN ('endpoint', 'external-endpoint') THEN
        PERFORM api.billing_raise('10355', 400, 'p_endpoint_type is invalid',
            'Use endpoint or external-endpoint');
    END IF;

    IF COALESCE(btrim(p_endpoint_name), '') = '' THEN
        PERFORM api.billing_raise('10355', 400, 'p_endpoint_name is required',
            'Pick the target from api.list_billing_targets');
    END IF;

    IF p_model IS NULL THEN
        PERFORM api.billing_raise('10355', 400, 'p_model is required',
            'Pick the target from api.list_billing_targets');
    END IF;
END;
$$;

-- ----------------------
-- RPCs
-- ----------------------

-- Candidates: targets in the ledger, plus the models of the endpoints and
-- external endpoints that exist now, so a new one can be priced before use.
-- price_* is the version in force today: the latest effective_from not after
-- today, the highest version within a day; a disabled one leaves it unpriced.
-- has_versions and first_usage_date tell the UI which dates a new version may
-- take: the first price of a target may start on its first day of usage.
CREATE OR REPLACE FUNCTION api.list_billing_targets(p_workspace TEXT)
RETURNS TABLE (
    workspace TEXT,
    endpoint_type TEXT,
    endpoint_name TEXT,
    model TEXT,
    in_ledger BOOLEAN,
    endpoint_exists BOOLEAN,
    enabled BOOLEAN,
    updated_at TIMESTAMPTZ,
    updated_by UUID,
    status TEXT,
    price_version INT,
    currency TEXT,
    mode TEXT,
    unified NUMERIC,
    input NUMERIC,
    output NUMERIC,
    cache_read NUMERIC,
    effective_from DATE,
    has_versions BOOLEAN,
    first_usage_date DATE
)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_today DATE := api.billing_today();
BEGIN
    PERFORM api.billing_require_read(p_workspace);

    RETURN QUERY
    WITH ledger AS (
        SELECT g.endpoint_type AS et, g.endpoint_name AS en, g.model_name AS m,
               min(g.usage_date) AS first_day
        FROM api.group_daily_usage g
        WHERE g.workspace = p_workspace
          -- Rows recorded before endpoint_type existed cannot be configured.
          AND g.endpoint_type IN ('endpoint', 'external-endpoint')
        GROUP BY g.endpoint_type, g.endpoint_name, g.model_name
    ), current_models AS (
        SELECT DISTINCT
            CASE wm.source WHEN 'external_endpoint' THEN 'external-endpoint' ELSE wm.source END AS et,
            wm.endpoint_name AS en,
            wm.model AS m
        FROM api.get_workspace_models(p_workspace) wm
    ), candidates AS (
        SELECT c.et, c.en, c.m,
               bool_or(c.src = 'ledger') AS in_ledger,
               bool_or(c.src = 'current') AS endpoint_exists,
               min(c.first_day) AS first_day
        FROM (
            SELECT l.et, l.en, l.m, 'ledger' AS src, l.first_day FROM ledger l
            UNION ALL
            SELECT cm.et, cm.en, cm.m, 'current', NULL::date FROM current_models cm
        ) c
        GROUP BY c.et, c.en, c.m
    )
    SELECT
        p_workspace,
        c.et,
        c.en,
        c.m,
        c.in_ledger,
        c.endpoint_exists,
        COALESCE(t.enabled, FALSE),
        t.updated_at,
        t.updated_by,
        CASE
            WHEN t.enabled IS NOT TRUE THEN 'not_metered'
            WHEN p.enabled IS TRUE THEN 'priced'
            ELSE 'unpriced'
        END,
        p.version,
        p.currency,
        p.mode,
        p.unified,
        p.input,
        p.output,
        p.cache_read,
        p.effective_from,
        EXISTS (
            SELECT 1 FROM api.billing_price_versions x
            WHERE x.workspace = p_workspace AND x.endpoint_type = c.et AND x.endpoint_name = c.en AND x.model = c.m),
        c.first_day
    FROM candidates c
    LEFT JOIN api.billing_metered_targets t
        ON t.workspace = p_workspace AND t.endpoint_type = c.et AND t.endpoint_name = c.en AND t.model = c.m
    LEFT JOIN LATERAL (
        SELECT v.*
        FROM api.billing_price_versions v
        WHERE v.workspace = p_workspace AND v.endpoint_type = c.et AND v.endpoint_name = c.en AND v.model = c.m
          AND v.effective_from <= v_today
        ORDER BY v.effective_from DESC, v.version DESC
        LIMIT 1
    ) p ON p.enabled
    ORDER BY c.et, c.en, c.m;
END;
$$;

CREATE OR REPLACE FUNCTION api.set_target_metering(
    p_workspace TEXT,
    p_endpoint_type TEXT,
    p_endpoint_name TEXT,
    p_model TEXT,
    p_enabled BOOLEAN
)
RETURNS api.billing_metered_targets
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_row api.billing_metered_targets;
BEGIN
    PERFORM api.billing_require_manage(p_workspace, p_endpoint_type, p_endpoint_name, p_model);

    IF p_enabled IS NULL THEN
        PERFORM api.billing_raise('10355', 400, 'p_enabled is required', 'Pass true or false');
    END IF;

    INSERT INTO api.billing_metered_targets AS t
        (workspace, endpoint_type, endpoint_name, model, enabled, updated_at, updated_by)
    VALUES (p_workspace, p_endpoint_type, p_endpoint_name, p_model, p_enabled, now(), auth.uid())
    ON CONFLICT (workspace, endpoint_type, endpoint_name, model)
    DO UPDATE SET enabled = EXCLUDED.enabled, updated_at = EXCLUDED.updated_at, updated_by = EXCLUDED.updated_by
    RETURNING t.* INTO v_row;

    RETURN v_row;
END;
$$;

-- The one writer of price versions. The caller holds the row lock of the
-- target's switch, which serialises concurrent appends, so max + 1 never
-- repeats a number.
CREATE OR REPLACE FUNCTION api.billing_append_version(
    p_workspace TEXT,
    p_endpoint_type TEXT,
    p_endpoint_name TEXT,
    p_model TEXT,
    p_currency TEXT,
    p_mode TEXT,
    p_unified NUMERIC,
    p_input NUMERIC,
    p_output NUMERIC,
    p_cache_read NUMERIC,
    p_effective_from DATE,
    p_enabled BOOLEAN,
    p_created_by UUID
)
RETURNS api.billing_price_versions
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
DECLARE
    v_row api.billing_price_versions;
BEGIN
    INSERT INTO api.billing_price_versions AS v
        (workspace, endpoint_type, endpoint_name, model, version, currency, mode,
         unified, input, output, cache_read, effective_from, enabled, created_by)
    SELECT p_workspace, p_endpoint_type, p_endpoint_name, p_model,
           COALESCE(max(x.version), 0) + 1, p_currency, p_mode,
           p_unified, p_input, p_output, p_cache_read, p_effective_from, p_enabled, p_created_by
    FROM api.billing_price_versions x
    WHERE x.workspace = p_workspace AND x.endpoint_type = p_endpoint_type
      AND x.endpoint_name = p_endpoint_name AND x.model = p_model
    RETURNING v.* INTO v_row;

    RETURN v_row;
END;
$$;

-- Appends a version; p_enabled = false disables pricing from its date and
-- takes no currency, mode or price. A version starts today or later, so costs
-- already shown never change. The exception is the first price of a target
-- (no version at all yet): it may start on the target's first day of usage,
-- so usage from before the price was set gets a cost.
CREATE OR REPLACE FUNCTION api.add_price_version(
    p_workspace TEXT,
    p_endpoint_type TEXT,
    p_endpoint_name TEXT,
    p_model TEXT,
    p_effective_from DATE,
    p_currency TEXT DEFAULT NULL,
    p_mode TEXT DEFAULT NULL,
    p_unified NUMERIC DEFAULT NULL,
    p_input NUMERIC DEFAULT NULL,
    p_output NUMERIC DEFAULT NULL,
    p_cache_read NUMERIC DEFAULT NULL,
    p_enabled BOOLEAN DEFAULT TRUE
)
RETURNS api.billing_price_versions
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_currency TEXT := upper(btrim(p_currency));
    v_row api.billing_price_versions;
    v_price NUMERIC;
    v_today DATE := api.billing_today();
    v_first_usage DATE;
BEGIN
    PERFORM api.billing_require_manage(p_workspace, p_endpoint_type, p_endpoint_name, p_model);

    -- Locks the switch so it cannot turn off while the version is added.
    PERFORM 1 FROM api.billing_metered_targets t
    WHERE t.workspace = p_workspace AND t.endpoint_type = p_endpoint_type
      AND t.endpoint_name = p_endpoint_name AND t.model = p_model
      AND t.enabled
    FOR UPDATE;
    IF NOT FOUND THEN
        PERFORM api.billing_raise('10351', 400, 'billing is not turned on for this target',
            'Turn billing on with api.set_target_metering before adding a price');
    END IF;

    IF p_effective_from IS NULL THEN
        PERFORM api.billing_raise('10356', 400, 'p_effective_from is required', 'Pass a date, e.g. today');
    END IF;

    IF p_enabled IS NULL THEN
        PERFORM api.billing_raise('10356', 400, 'p_enabled is required', 'Pass true, or false to disable the price');
    END IF;

    IF NOT p_enabled THEN
        IF p_currency IS NOT NULL OR p_mode IS NOT NULL OR p_unified IS NOT NULL
           OR p_input IS NOT NULL OR p_output IS NOT NULL OR p_cache_read IS NOT NULL THEN
            PERFORM api.billing_raise('10352', 400, 'a disabled version takes no currency, mode or price',
                'Pass p_effective_from and p_enabled = false only');
        END IF;
    ELSIF v_currency IS NULL OR v_currency !~ '^[A-Z]{3}$' THEN
        PERFORM api.billing_raise('10354', 400, format('currency %s is not an ISO 4217 code', COALESCE(p_currency, '(null)')),
            'Use a three-letter ISO 4217 code such as CNY or USD');
    END IF;

    IF p_enabled AND (p_mode IS NULL OR p_mode NOT IN ('unified', 'split')) THEN
        PERFORM api.billing_raise('10352', 400, 'p_mode is invalid', 'Use unified or split');
    END IF;

    IF p_mode = 'unified' AND (p_unified IS NULL OR p_input IS NOT NULL OR p_output IS NOT NULL OR p_cache_read IS NOT NULL) THEN
        PERFORM api.billing_raise('10352', 400, 'unified mode takes p_unified only',
            'Pass p_unified, and leave p_input, p_output and p_cache_read empty');
    END IF;

    IF p_mode = 'split' AND (p_unified IS NOT NULL OR p_input IS NULL OR p_output IS NULL) THEN
        PERFORM api.billing_raise('10352', 400, 'split mode takes p_input and p_output, and optionally p_cache_read',
            'Pass p_input and p_output, and leave p_unified empty');
    END IF;

    FOREACH v_price IN ARRAY ARRAY[p_unified, p_input, p_output, p_cache_read] LOOP
        IF v_price < 0 OR v_price IN ('NaN', 'Infinity') THEN
            PERFORM api.billing_raise('10353', 400, 'prices must be finite and not negative',
                'Use 0 or more; 0 is a valid free price');
        END IF;
    END LOOP;

    -- Decided under the switch lock taken above, which also serialises the
    -- numbering: of two concurrent first prices, the second sees the first.
    IF p_effective_from < v_today THEN
        IF NOT p_enabled THEN
            PERFORM api.billing_raise('10359', 400,
                format('a disabled version takes effect on %s at the earliest', v_today),
                'Pick today or a later date');
        END IF;

        IF EXISTS (
            SELECT 1 FROM api.billing_price_versions x
            WHERE x.workspace = p_workspace AND x.endpoint_type = p_endpoint_type
              AND x.endpoint_name = p_endpoint_name AND x.model = p_model
        ) THEN
            PERFORM api.billing_raise('10359', 400,
                format('a new price version takes effect on %s at the earliest', v_today),
                'Pick today or a later date; only the first price of a target may start in the past');
        END IF;

        SELECT min(g.usage_date) INTO v_first_usage
        FROM api.group_daily_usage g
        WHERE g.workspace = p_workspace AND g.endpoint_type = p_endpoint_type
          AND g.endpoint_name = p_endpoint_name AND g.model_name = p_model;

        IF v_first_usage IS NULL OR v_first_usage >= v_today THEN
            PERFORM api.billing_raise('10359', 400,
                format('this target has no usage before today, so its first price takes effect on %s at the earliest', v_today),
                'Pick today or a later date');
        ELSIF p_effective_from < v_first_usage THEN
            PERFORM api.billing_raise('10359', 400,
                format('the first price takes effect on %s at the earliest, the first day of usage of this target', v_first_usage),
                'Pick the first day of usage or a later date');
        END IF;
    END IF;

    v_row := api.billing_append_version(
        p_workspace, p_endpoint_type, p_endpoint_name, p_model, v_currency, p_mode,
        p_unified, p_input, p_output, p_cache_read,
        p_effective_from, p_enabled, auth.uid());

    RETURN v_row;
END;
$$;

-- Newest first: effective_from, then version. current marks the version in force
-- today, if it is enabled. A disabled version has no currency, mode or price.
CREATE OR REPLACE FUNCTION api.list_price_versions(
    p_workspace TEXT,
    p_endpoint_type TEXT,
    p_endpoint_name TEXT,
    p_model TEXT
)
RETURNS TABLE (
    version INT,
    workspace TEXT,
    endpoint_type TEXT,
    endpoint_name TEXT,
    model TEXT,
    currency TEXT,
    mode TEXT,
    unified NUMERIC,
    input NUMERIC,
    output NUMERIC,
    cache_read NUMERIC,
    effective_from DATE,
    enabled BOOLEAN,
    created_at TIMESTAMPTZ,
    created_by UUID,
    current BOOLEAN
)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_today DATE := api.billing_today();
BEGIN
    PERFORM api.billing_require_read(p_workspace);

    RETURN QUERY
    WITH versions AS (
        SELECT v.*
        FROM api.billing_price_versions v
        WHERE v.workspace = p_workspace AND v.endpoint_type = p_endpoint_type
          AND v.endpoint_name = p_endpoint_name AND v.model = p_model
    ), in_force AS (
        SELECT vv.version, vv.enabled
        FROM versions vv
        WHERE vv.effective_from <= v_today
        ORDER BY vv.effective_from DESC, vv.version DESC
        LIMIT 1
    )
    SELECT v.version, v.workspace, v.endpoint_type, v.endpoint_name, v.model, v.currency, v.mode,
           v.unified, v.input, v.output, v.cache_read, v.effective_from, v.enabled,
           v.created_at, v.created_by,
           EXISTS (SELECT 1 FROM in_force f WHERE f.version = v.version AND f.enabled)
    FROM versions v
    ORDER BY v.effective_from DESC, v.version DESC;
END;
$$;

REVOKE ALL ON FUNCTION api.billing_today() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION api.billing_today() TO api_user, service_role;
REVOKE ALL ON FUNCTION api.billing_raise(TEXT, INTEGER, TEXT, TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.billing_append_version(TEXT, TEXT, TEXT, TEXT, TEXT, TEXT, NUMERIC, NUMERIC, NUMERIC, NUMERIC, DATE, BOOLEAN, UUID) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.billing_require_read(TEXT) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.billing_require_manage(TEXT, TEXT, TEXT, TEXT) FROM PUBLIC;

-- ----------------------
-- Append-only guard
-- ----------------------

-- Past costs are priced from these rows, so a stored version must never
-- change. Row triggers stop ordinary UPDATE and DELETE only: TRUNCATE and
-- DROP TABLE are not row events, and a superuser can still clean up under
-- session_replication_role = replica, as the database tests do.
CREATE OR REPLACE FUNCTION api.billing_price_versions_append_only()
RETURNS TRIGGER
LANGUAGE plpgsql
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'api.billing_price_versions is append-only: % is not allowed, append a new version instead', TG_OP
        USING ERRCODE = 'restrict_violation';
END;
$$;

CREATE TRIGGER billing_price_versions_append_only
    BEFORE UPDATE OR DELETE ON api.billing_price_versions
    FOR EACH ROW
    EXECUTE FUNCTION api.billing_price_versions_append_only();

-- ----------------------
-- Stop pricing when an endpoint is deleted
-- ----------------------

-- A deleted endpoint must not keep a price that a later endpoint of the same
-- name would silently inherit. Each priced target of it gets a disabled
-- version from tomorrow: today's usage was produced before the deletion and
-- stays priced. An endpoint is soft-deleted first (deletion_timestamp set)
-- and removed by the controller afterwards, so both events are handled; a
-- target whose latest version is already disabled is skipped, which makes the
-- second event a no-op. A version dated after tomorrow keeps its day, so the
-- new one still sorts last.
CREATE OR REPLACE FUNCTION api.billing_disable_deleted_endpoint()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_meta api.metadata;
    v_type TEXT := TG_ARGV[0];
    v_target RECORD;
    v_latest api.billing_price_versions;
BEGIN
    IF TG_OP = 'DELETE' THEN
        v_meta := OLD.metadata;
    ELSE
        v_meta := NEW.metadata;
    END IF;

    FOR v_target IN
        SELECT t.model
        FROM api.billing_metered_targets t
        WHERE t.workspace = v_meta.workspace AND t.endpoint_type = v_type AND t.endpoint_name = v_meta.name
        ORDER BY t.model
        FOR UPDATE
    LOOP
        SELECT v.* INTO v_latest
        FROM api.billing_price_versions v
        WHERE v.workspace = v_meta.workspace AND v.endpoint_type = v_type
          AND v.endpoint_name = v_meta.name AND v.model = v_target.model
        ORDER BY v.effective_from DESC, v.version DESC
        LIMIT 1;

        IF FOUND AND v_latest.enabled THEN
            PERFORM api.billing_append_version(
                v_meta.workspace, v_type, v_meta.name, v_target.model, NULL, NULL,
                NULL, NULL, NULL, NULL,
                GREATEST(v_latest.effective_from, api.billing_today() + 1), FALSE, NULL);
        END IF;
    END LOOP;

    RETURN NULL;
END;
$$;

REVOKE ALL ON FUNCTION api.billing_disable_deleted_endpoint() FROM PUBLIC;

CREATE TRIGGER billing_disable_on_endpoint_soft_delete
    AFTER UPDATE ON api.endpoints
    FOR EACH ROW
    WHEN ((OLD.metadata).deletion_timestamp IS NULL AND (NEW.metadata).deletion_timestamp IS NOT NULL)
    EXECUTE FUNCTION api.billing_disable_deleted_endpoint('endpoint');

CREATE TRIGGER billing_disable_on_endpoint_delete
    AFTER DELETE ON api.endpoints
    FOR EACH ROW
    WHEN ((OLD.metadata).deletion_timestamp IS NULL)
    EXECUTE FUNCTION api.billing_disable_deleted_endpoint('endpoint');

CREATE TRIGGER billing_disable_on_external_endpoint_soft_delete
    AFTER UPDATE ON api.external_endpoints
    FOR EACH ROW
    WHEN ((OLD.metadata).deletion_timestamp IS NULL AND (NEW.metadata).deletion_timestamp IS NOT NULL)
    EXECUTE FUNCTION api.billing_disable_deleted_endpoint('external-endpoint');

CREATE TRIGGER billing_disable_on_external_endpoint_delete
    AFTER DELETE ON api.external_endpoints
    FOR EACH ROW
    WHEN ((OLD.metadata).deletion_timestamp IS NULL)
    EXECUTE FUNCTION api.billing_disable_deleted_endpoint('external-endpoint');
