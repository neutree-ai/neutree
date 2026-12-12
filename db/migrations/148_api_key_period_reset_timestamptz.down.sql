DROP FUNCTION api.api_key_period_reset(TEXT);

CREATE FUNCTION api.api_key_period_reset(p_period TEXT)
RETURNS DATE
LANGUAGE sql STABLE
AS $$
    SELECT CASE p_period
        WHEN 'daily'   THEN CURRENT_DATE + 1
        WHEN 'weekly'  THEN (date_trunc('week',  CURRENT_DATE) + interval '1 week')::date
        WHEN 'monthly' THEN (date_trunc('month', CURRENT_DATE) + interval '1 month')::date
        WHEN 'yearly'  THEN (date_trunc('year',  CURRENT_DATE) + interval '1 year')::date
        ELSE (date_trunc('month', CURRENT_DATE) + interval '1 month')::date
    END;
$$;

DROP FUNCTION api.get_group_token_pools(TEXT, TEXT);

CREATE FUNCTION api.get_group_token_pools(
    p_kind TEXT DEFAULT NULL,
    p_name TEXT DEFAULT NULL
)
RETURNS TABLE (
    kind TEXT,
    name TEXT,
    token_limit BIGINT,
    period TEXT,
    used BIGINT,
    remaining BIGINT,
    period_start DATE,
    resets_at DATE
)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    IF api.has_permission(auth.uid(), 'group_policy:read', NULL) IS NOT TRUE
        AND NOT (p_kind IS NOT DISTINCT FROM 'Team' AND p_name IS NOT NULL
                 AND api.can_read_team_usage(auth.uid(), p_name) IS TRUE) THEN
        RAISE insufficient_privilege
            USING message = 'global group_policy:read is required to read group token pools, or team_usage:read to read that Team''s pool';
    END IF;

    RETURN QUERY
    SELECT x.kind, x.name, x.token_limit, x.period, x.used, x.token_limit - x.used,
           api.api_key_period_start(x.period), api.api_key_period_reset(x.period)
    FROM (
        SELECT (p.spec).subject_kind AS kind,
               (p.spec).subject_name AS name,
               ((p.spec).token_quota ->> 'limit')::BIGINT AS token_limit,
               (p.spec).token_quota ->> 'period' AS period,
               api.group_token_pool_usage((p.spec).subject_kind, (p.spec).subject_name,
                                          (p.spec).token_quota ->> 'period') AS used
        FROM api.group_policies p
        WHERE (p.spec).token_quota IS NOT NULL
          AND (p.spec).subject_kind IN ('Team', 'OrgUnit')
          AND (p_kind IS NULL OR (p.spec).subject_kind = p_kind)
          AND (p_name IS NULL OR (p.spec).subject_name = p_name)
    ) x
    ORDER BY x.kind, x.name;
END;
$$;
