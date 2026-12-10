DROP FUNCTION IF EXISTS api.reset_api_key_quota(UUID, TEXT);

-- Restore the usage readers from 070, 099 and 132.
CREATE OR REPLACE FUNCTION api.api_key_period_usage(p_id UUID, p_period TEXT)
RETURNS BIGINT
LANGUAGE plpgsql STABLE SECURITY DEFINER
AS $$
BEGIN
    IF NOT api.can_read_api_key_usage(p_id) THEN
        RAISE EXCEPTION 'permission denied';
    END IF;
    RETURN COALESCE((
        SELECT SUM((d.spec).total_usage)
        FROM api.api_daily_usage d
        WHERE (d.spec).api_key_id = p_id
          AND (d.spec).usage_date >= CASE p_period
                WHEN 'daily'   THEN CURRENT_DATE
                WHEN 'weekly'  THEN date_trunc('week',  CURRENT_DATE)::date
                WHEN 'monthly' THEN date_trunc('month', CURRENT_DATE)::date
                WHEN 'yearly'  THEN date_trunc('year',  CURRENT_DATE)::date
                ELSE date_trunc('month', CURRENT_DATE)::date
              END
          AND (d.spec).usage_date <= CURRENT_DATE
    ), 0)::bigint;
END;
$$;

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
    v_ledger_type TEXT;
BEGIN
    IF NOT api.can_read_api_key_usage(p_id) THEN
        RAISE EXCEPTION 'permission denied';
    END IF;

    v_ledger_type := CASE p_type
        WHEN 'internal' THEN 'endpoint'
        WHEN 'external' THEN 'external-endpoint'
        ELSE p_type
    END;

    RETURN COALESCE((
        SELECT SUM(COALESCE((kv.value ->> 'total')::bigint, 0))
        FROM api.api_daily_usage d
        CROSS JOIN LATERAL jsonb_each(
            COALESCE((d.spec).detailed_dimensional_usage, '{}'::jsonb)
        ) AS kv
        WHERE (d.spec).api_key_id = p_id
          AND (d.spec).usage_date >= api.api_key_period_start(p_period)
          AND (d.spec).usage_date <= CURRENT_DATE
          AND substr(
                  kv.key,
                  length(split_part(kv.key, '|', 1)) + length(split_part(kv.key, '|', 2)) + 3
              ) = p_model
          AND (v_ledger_type IS NULL OR split_part(kv.key, '|', 1) = v_ledger_type)
          AND (p_endpoint IS NULL OR split_part(kv.key, '|', 2) = p_endpoint)
    ), 0)::bigint;
END;
$$;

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
               COALESCE(SUM((d.spec).total_usage), 0)::bigint AS used
        FROM scoped s
        LEFT JOIN api.api_daily_usage d
               ON (d.spec).api_key_id = s.id
              AND (d.spec).usage_date >= s.period_start
              AND (d.spec).usage_date <= CURRENT_DATE
        GROUP BY s.id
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
               COALESCE(SUM(x.used), 0)::bigint AS used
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
        GROUP BY e.id, e.model, e.ep_type, e.ep_name, e.token_limit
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

DROP FUNCTION IF EXISTS api.api_key_quota_baseline(UUID, DATE, TEXT, TEXT, TEXT);
DROP FUNCTION IF EXISTS api.api_key_model_period_raw_usage(UUID, DATE, TEXT, TEXT, TEXT);
DROP FUNCTION IF EXISTS api.api_key_period_raw_usage(UUID, DATE);

DROP TABLE IF EXISTS api.api_key_quota_resets;
