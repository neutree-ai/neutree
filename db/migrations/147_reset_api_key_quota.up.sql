-- API key quota reset: the owner of a key (or whoever may update it) sets the
-- tokens used so far in the current period back to zero, for the whole key or
-- for one model. Usage records are kept; a reset stores the usage at that moment
-- as a baseline, and the quota readers subtract it. The baseline belongs to one
-- period_start, so it stops counting when the next period begins.

-- One row per reset, kept as the audit trail. model, endpoint_type and
-- endpoint_name are NULL for the whole key; for a model they are the scope of
-- its allowed_models entry, in the gateway vocabulary.
CREATE TABLE api.api_key_quota_resets (
    id BIGSERIAL PRIMARY KEY,
    api_key_id UUID NOT NULL REFERENCES api.api_keys(id) ON DELETE CASCADE,
    model TEXT,
    endpoint_type TEXT,
    endpoint_name TEXT,
    period TEXT NOT NULL,
    period_start DATE NOT NULL,
    baseline BIGINT NOT NULL,
    reset_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    actor UUID
);

CREATE INDEX api_key_quota_resets_key_period_idx
    ON api.api_key_quota_resets (api_key_id, period_start);

ALTER TABLE api.api_key_quota_resets ENABLE ROW LEVEL SECURITY;

-- Rows are visible with their key; writes go through api.reset_api_key_quota.
CREATE POLICY "api_key_quota_resets read policy" ON api.api_key_quota_resets
    FOR SELECT
    USING (EXISTS (SELECT 1 FROM api.api_keys k WHERE k.id = api_key_id));

-- Tokens a key used from p_period_start to today, before any reset.
CREATE OR REPLACE FUNCTION api.api_key_period_raw_usage(p_id UUID, p_period_start DATE)
RETURNS BIGINT
LANGUAGE sql STABLE
AS $$
    SELECT COALESCE(SUM((d.spec).total_usage), 0)::bigint
    FROM api.api_daily_usage d
    WHERE (d.spec).api_key_id = p_id
      AND (d.spec).usage_date >= p_period_start
      AND (d.spec).usage_date <= CURRENT_DATE;
$$;

-- The same for one allowed_models entry. See api_key_model_period_usage (099)
-- for the ledger key layout and the endpoint type spellings.
CREATE OR REPLACE FUNCTION api.api_key_model_period_raw_usage(
    p_id           UUID,
    p_period_start DATE,
    p_model        TEXT,
    p_type         TEXT,
    p_endpoint     TEXT
)
RETURNS BIGINT
LANGUAGE sql STABLE
AS $$
    SELECT COALESCE(SUM(COALESCE((kv.value ->> 'total')::bigint, 0)), 0)::bigint
    FROM api.api_daily_usage d
    CROSS JOIN LATERAL jsonb_each(
        COALESCE((d.spec).detailed_dimensional_usage, '{}'::jsonb)
    ) AS kv
    WHERE (d.spec).api_key_id = p_id
      AND (d.spec).usage_date >= p_period_start
      AND (d.spec).usage_date <= CURRENT_DATE
      AND substr(
              kv.key,
              length(split_part(kv.key, '|', 1)) + length(split_part(kv.key, '|', 2)) + 3
          ) = p_model
      AND (p_type IS NULL OR split_part(kv.key, '|', 1) = CASE p_type
              WHEN 'internal' THEN 'endpoint'
              WHEN 'external' THEN 'external-endpoint'
              ELSE p_type
          END)
      AND (p_endpoint IS NULL OR split_part(kv.key, '|', 2) = p_endpoint);
$$;

-- The baseline of the latest reset in this period; 0 without one. Pass NULL
-- model, type and endpoint for the whole key.
CREATE OR REPLACE FUNCTION api.api_key_quota_baseline(
    p_id           UUID,
    p_period_start DATE,
    p_model        TEXT,
    p_type         TEXT,
    p_endpoint     TEXT
)
RETURNS BIGINT
LANGUAGE sql STABLE
AS $$
    SELECT COALESCE((
        SELECT r.baseline
        FROM api.api_key_quota_resets r
        WHERE r.api_key_id = p_id
          AND r.period_start = p_period_start
          AND r.model IS NOT DISTINCT FROM p_model
          AND r.endpoint_type IS NOT DISTINCT FROM p_type
          AND r.endpoint_name IS NOT DISTINCT FROM p_endpoint
        ORDER BY r.reset_at DESC, r.id DESC
        LIMIT 1
    ), 0)::bigint;
$$;

-- Callers check permission themselves; these read usage of any key.
REVOKE ALL ON FUNCTION api.api_key_period_raw_usage(UUID, DATE) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.api_key_model_period_raw_usage(UUID, DATE, TEXT, TEXT, TEXT) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.api_key_quota_baseline(UUID, DATE, TEXT, TEXT, TEXT) FROM PUBLIC, anonymous, api_user;

-- Body otherwise that of 070. The floor is for usage records deleted after a
-- reset, which would otherwise show negative usage.
CREATE OR REPLACE FUNCTION api.api_key_period_usage(p_id UUID, p_period TEXT)
RETURNS BIGINT
LANGUAGE plpgsql STABLE SECURITY DEFINER
AS $$
DECLARE
    v_start DATE := api.api_key_period_start(p_period);
BEGIN
    IF NOT api.can_read_api_key_usage(p_id) THEN
        RAISE EXCEPTION 'permission denied';
    END IF;
    RETURN GREATEST(
        api.api_key_period_raw_usage(p_id, v_start)
            - api.api_key_quota_baseline(p_id, v_start, NULL, NULL, NULL),
        0);
END;
$$;

-- Body otherwise that of 099.
CREATE OR REPLACE FUNCTION api.api_key_model_period_usage(
    p_id       UUID,
    p_period   TEXT,
    p_model    TEXT,
    p_type     TEXT DEFAULT NULL,
    p_endpoint TEXT DEFAULT NULL
)
RETURNS BIGINT
LANGUAGE plpgsql STABLE SECURITY DEFINER
AS $$
DECLARE
    v_start DATE := api.api_key_period_start(p_period);
BEGIN
    IF NOT api.can_read_api_key_usage(p_id) THEN
        RAISE EXCEPTION 'permission denied';
    END IF;
    RETURN GREATEST(
        api.api_key_model_period_raw_usage(p_id, v_start, p_model, p_type, p_endpoint)
            - api.api_key_quota_baseline(p_id, v_start, p_model, p_type, p_endpoint),
        0);
END;
$$;

-- Body otherwise that of 132: used figures net of the latest reset.
CREATE OR REPLACE FUNCTION api.get_api_keys_usage_summary(
    p_workspace   TEXT,
    p_api_key_ids UUID[] DEFAULT NULL
)
RETURNS TABLE (
    api_key_id       UUID,
    period           TEXT,
    granularity      TEXT,
    token_limit      BIGINT,
    used             BIGINT,
    remaining        BIGINT,
    top_model        TEXT,
    top_model_type   TEXT,
    top_model_used   BIGINT,
    top_model_limit  BIGINT,
    limited_models   INTEGER
)
LANGUAGE plpgsql STABLE SECURITY DEFINER
AS $$
DECLARE
    v_can_read_workspace BOOLEAN;
BEGIN
    v_can_read_workspace := api.has_permission(
        auth.uid(), 'workspace:usage-read', p_workspace
    );

    RETURN QUERY
    WITH visible AS (
        SELECT k.id,
               (k.spec).limits AS limits,
               COALESCE((k.spec).limits #>> '{token_quota,period}', 'monthly') AS period,
               EXISTS (
                   SELECT 1
                   FROM jsonb_array_elements(
                       api.api_key_allowed_models((k.spec).limits)
                   ) AS e
                   WHERE e ->> 'token_limit' IS NOT NULL
               ) AS has_per_model
        FROM api.api_keys k
        WHERE (k.metadata).workspace = p_workspace
          AND (k.metadata).deletion_timestamp IS NULL
          AND (v_can_read_workspace OR api.can_read_api_key_owner_usage(k.user_id, k.service_account_id))
          AND (p_api_key_ids IS NULL OR k.id = ANY (p_api_key_ids))
    ),
    scoped AS (
        SELECT v.*, api.api_key_period_start(v.period) AS period_start
        FROM visible v
        WHERE v.has_per_model
           OR (
                (v.limits #>> '{token_quota,limit}') IS NOT NULL
                AND (v.limits #>> '{token_quota,limit}')::bigint > 0
              )
    ),
    -- Whole-key totals: one pass.
    totals AS (
        SELECT s.id,
               GREATEST(
                   COALESCE(SUM((d.spec).total_usage), 0)::bigint
                       - api.api_key_quota_baseline(s.id, s.period_start, NULL, NULL, NULL),
                   0) AS used
        FROM scoped s
        LEFT JOIN api.api_daily_usage d
               ON (d.spec).api_key_id = s.id
              AND (d.spec).usage_date >= s.period_start
              AND (d.spec).usage_date <= CURRENT_DATE
        GROUP BY s.id, s.period_start
    ),
    -- Per-entry figures, only for keys actually on per-model quotas.
    entries AS (
        SELECT s.id,
               s.period_start,
               e ->> 'model'                     AS model,
               NULLIF(e ->> 'type', '')          AS ep_type,
               NULLIF(e ->> 'endpoint_name', '') AS ep_name,
               (e ->> 'token_limit')::bigint     AS token_limit
        FROM scoped s
        CROSS JOIN LATERAL jsonb_array_elements(
            api.api_key_allowed_models(s.limits)
        ) AS e
        WHERE s.has_per_model
          AND e ->> 'token_limit' IS NOT NULL
    ),
    -- The ledger's detail keys, expanded once for the keys in scope. The first
    -- segment is the ledger's own spelling of the endpoint type, which is not
    -- the gateway's -- see api_key_model_period_usage for why they differ.
    detail AS (
        SELECT (d.spec).api_key_id AS id,
               (d.spec).usage_date AS usage_date,
               split_part(kv.key, '|', 1) AS ledger_type,
               split_part(kv.key, '|', 2) AS ep_name,
               substr(kv.key,
                      length(split_part(kv.key, '|', 1))
                    + length(split_part(kv.key, '|', 2)) + 3) AS model,
               COALESCE((kv.value ->> 'total')::bigint, 0) AS used
        FROM api.api_daily_usage d
        CROSS JOIN LATERAL jsonb_each(
            COALESCE((d.spec).detailed_dimensional_usage, '{}'::jsonb)
        ) AS kv
        WHERE (d.spec).api_key_id IN (SELECT id FROM entries)
          AND (d.spec).usage_date <= CURRENT_DATE
    ),
    per_entry AS (
        SELECT e.id, e.model, e.ep_type, e.ep_name, e.token_limit,
               GREATEST(
                   COALESCE(SUM(x.used), 0)::bigint
                       - api.api_key_quota_baseline(e.id, e.period_start, e.model, e.ep_type, e.ep_name),
                   0) AS used
        FROM entries e
        LEFT JOIN detail x
               ON x.id = e.id
              AND x.usage_date >= e.period_start
              AND x.model = e.model
              AND (e.ep_type IS NULL OR x.ledger_type = CASE e.ep_type
                       WHEN 'internal' THEN 'endpoint'
                       WHEN 'external' THEN 'external-endpoint'
                       ELSE e.ep_type END)
              AND (e.ep_name IS NULL OR x.ep_name = e.ep_name)
        GROUP BY e.id, e.period_start, e.model, e.ep_type, e.ep_name, e.token_limit
    ),
    -- Most utilised entry per key. Over-limit entries sort first by
    -- construction: their ratio is above 1, which is exactly what a list should
    -- surface.
    top AS (
        SELECT DISTINCT ON (pe.id)
               pe.id, pe.model, pe.ep_type, pe.used, pe.token_limit
        FROM per_entry pe
        ORDER BY pe.id, (pe.used::numeric / NULLIF(pe.token_limit, 0)) DESC NULLS LAST,
                 pe.model, pe.ep_type NULLS FIRST, pe.ep_name NULLS FIRST
    ),
    counts AS (
        SELECT id, count(*)::int AS limited_models FROM per_entry GROUP BY id
    )
    SELECT s.id,
           s.period,
           CASE WHEN s.has_per_model THEN 'per_model' ELSE 'overall' END,
           CASE WHEN s.has_per_model THEN NULL::bigint
                ELSE (s.limits #>> '{token_quota,limit}')::bigint END,
           t.used,
           CASE WHEN s.has_per_model THEN NULL::bigint
                ELSE (s.limits #>> '{token_quota,limit}')::bigint - t.used END,
           top.model,
           top.ep_type,
           top.used,
           top.token_limit,
           COALESCE(c.limited_models, 0)
    FROM scoped s
    JOIN totals t ON t.id = s.id
    LEFT JOIN top ON top.id = s.id
    LEFT JOIN counts c ON c.id = s.id;
END;
$$;

-- Sets the current-period usage of the API key p_id back to zero: of the whole
-- key when p_model is NULL, else of every allowed_models entry of p_model that
-- carries a token_limit. On a key with per-model limits a whole-key reset
-- resets every limited entry. Returns the rows recorded. Allowed to whoever may
-- update the key. Group token pools are not reset.
CREATE OR REPLACE FUNCTION api.reset_api_key_quota(p_id UUID, p_model TEXT DEFAULT NULL)
RETURNS SETOF api.api_key_quota_resets
SECURITY DEFINER LANGUAGE plpgsql AS $$
DECLARE
    v_key    api.api_keys;
    v_limits JSONB;
    v_period TEXT;
    v_start  DATE;
    v_has_per_model BOOLEAN;
BEGIN
    -- FOR UPDATE serialises resets of one key, so the latest row by reset_at is
    -- also the one with the latest baseline.
    SELECT * INTO v_key
    FROM api.api_keys
    WHERE id = p_id
      AND api.can_act_on_api_key(user_id, service_account_id, 'service_account:update')
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'API key not found or permission denied' USING ERRCODE = '42501';
    END IF;

    v_limits := COALESCE((v_key.spec).limits, '{}'::jsonb);
    v_period := COALESCE(v_limits #>> '{token_quota,period}', 'monthly');
    v_start := api.api_key_period_start(v_period);

    SELECT EXISTS (
        SELECT 1
        FROM jsonb_array_elements(api.api_key_allowed_models(v_limits)) AS e
        WHERE e ->> 'token_limit' IS NOT NULL
    ) INTO v_has_per_model;

    IF p_model IS NULL AND NOT v_has_per_model THEN
        IF COALESCE((v_limits #>> '{token_quota,limit}')::bigint, 0) <= 0 THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10338","message": "the API key has no token quota to reset","hint": "Set token_quota or a token_limit on allowed_models first"}',
                      detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        RETURN QUERY
        INSERT INTO api.api_key_quota_resets
            (api_key_id, model, endpoint_type, endpoint_name, period, period_start, baseline, actor)
        VALUES
            (p_id, NULL, NULL, NULL, v_period, v_start,
             api.api_key_period_raw_usage(p_id, v_start), auth.uid())
        RETURNING *;
        RETURN;
    END IF;

    RETURN QUERY
    INSERT INTO api.api_key_quota_resets
        (api_key_id, model, endpoint_type, endpoint_name, period, period_start, baseline, actor)
    -- The overall quota is not enforced next to per-model limits (099), so a
    -- whole-key reset of such a key resets its limited entries instead.
    SELECT p_id, e.model, e.ep_type, e.ep_name, v_period, v_start,
           api.api_key_model_period_raw_usage(p_id, v_start, e.model, e.ep_type, e.ep_name),
           auth.uid()
    FROM (
        SELECT DISTINCT
               e ->> 'model'                     AS model,
               NULLIF(e ->> 'type', '')          AS ep_type,
               NULLIF(e ->> 'endpoint_name', '') AS ep_name
        FROM jsonb_array_elements(api.api_key_allowed_models(v_limits)) AS e
        WHERE (p_model IS NULL OR e ->> 'model' = p_model)
          AND e ->> 'token_limit' IS NOT NULL
    ) e
    RETURNING *;

    IF NOT FOUND THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10337","message": "the model has no token limit on this API key","hint": "Pass a model whose allowed_models entry has a token_limit, or omit p_model to reset the whole key"}',
                  detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;
END;
$$;
