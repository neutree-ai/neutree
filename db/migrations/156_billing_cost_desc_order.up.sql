-- Cost lines newest first: api.get_cost_usage pages from p_end_date backwards and
-- within a day by workspace, endpoint type, endpoint name, model and dimension
-- key ascending. The signature, columns, security settings and cursor format
-- (date, workspace, endpoint_type, endpoint_name, model, dim_key) are those of
-- 152_billing_cost.
CREATE OR REPLACE FUNCTION api.get_cost_usage(
    p_start_date DATE,
    p_end_date DATE,
    p_workspace TEXT DEFAULT NULL,
    p_dimension TEXT DEFAULT NULL,
    p_within_dim TEXT DEFAULT NULL,
    p_within_key TEXT DEFAULT NULL,
    p_endpoint_type TEXT DEFAULT NULL,
    p_endpoint_name TEXT DEFAULT NULL,
    p_model TEXT DEFAULT NULL,
    p_limit INTEGER DEFAULT NULL,
    p_after TEXT[] DEFAULT NULL,
    p_team TEXT DEFAULT NULL,
    p_org_unit TEXT DEFAULT NULL,
    p_direct BOOLEAN DEFAULT FALSE,
    p_user_id UUID DEFAULT NULL,
    p_service_account_id UUID DEFAULT NULL
)
RETURNS TABLE (
    date DATE,
    workspace TEXT,
    endpoint_type TEXT,
    endpoint_name TEXT,
    model TEXT,
    dim_key TEXT,
    dim_label TEXT,
    ledger_rows BIGINT,
    total_tokens BIGINT,
    prompt_tokens BIGINT,
    completion_tokens BIGINT,
    cache_read_tokens BIGINT,
    bad_cache_rows BIGINT,
    bad_cache_total_tokens BIGINT,
    bad_cache_prompt_tokens BIGINT,
    bad_cache_completion_tokens BIGINT
)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
SET plan_cache_mode = force_custom_plan
AS $$
#variable_conflict use_column
DECLARE
    v_dims TEXT[] := ARRAY[p_dimension, p_within_dim];
    v_known TEXT[] := ARRAY['model', 'endpoint', 'user', 'application', 'team', 'department', 'date',
                            'consumer', 'breakdown'];
    v_direct BOOLEAN := COALESCE(p_direct, FALSE);
    v_unassigned BOOLEAN := v_direct AND p_org_unit IS NULL;
    -- A Team and the users under no OrgUnit break down into who used them.
    v_by_consumer BOOLEAN := p_team IS NOT NULL OR v_unassigned;
    -- NULL = no filter; an unknown name matches no row.
    v_filter_team INTEGER := api.usage_filter_team_id(p_team);
    v_filter_units INTEGER[] := api.usage_filter_org_unit_ids(p_org_unit, v_direct);
    v_parent INTEGER := (api.usage_filter_org_unit_ids(p_org_unit, TRUE))[1];
    -- Ledger rows a page window aims at; grows while pages stay short, as
    -- readable or in-scope rows may be few among them.
    v_window BIGINT := p_limit;
    v_after_date DATE;
    v_to DATE := p_end_date;
    v_from DATE;
    v_left BIGINT := p_limit;
    v_n BIGINT;
BEGIN
    IF p_start_date IS NULL OR p_end_date IS NULL OR p_start_date > p_end_date THEN
        PERFORM api.billing_raise('10357', 400, 'p_start_date and p_end_date are required, start not after end',
            'Pass an inclusive date range, e.g. 2026-11-01 to 2026-11-30');
    END IF;

    IF (p_dimension IS NOT NULL AND NOT p_dimension = ANY (v_known))
       OR (p_within_dim IS NOT NULL AND NOT p_within_dim = ANY (v_known)) THEN
        PERFORM api.billing_raise('10357', 400, 'unknown cost dimension',
            'Use model, endpoint, user, application, team, department, date, consumer or breakdown');
    END IF;

    IF (p_within_dim IS NULL) <> (p_within_key IS NULL) OR p_within_dim = p_dimension THEN
        PERFORM api.billing_raise('10357', 400, 'p_within_dim and p_within_key go together, on another dimension',
            'Pass both to drill into one key, with p_dimension set to a different dimension or left empty');
    END IF;

    IF p_limit IS NOT NULL AND p_limit < 1
       OR p_after IS NOT NULL AND (p_limit IS NULL OR cardinality(p_after) <> 6 OR array_position(p_after, NULL) IS NOT NULL) THEN
        PERFORM api.billing_raise('10357', 400, 'p_limit must be positive; p_after needs p_limit and six values',
            'Pass p_after as the last line of the previous page: date, workspace, endpoint_type, endpoint_name, model, dim_key');
    END IF;

    -- p_after is the last line of the previous page; its day is the newest day
    -- this page may read, and the rest of the cursor skips that day's earlier
    -- lines.
    IF p_after IS NOT NULL THEN
        v_after_date := p_after[1]::DATE;
        v_to := LEAST(v_to, v_after_date);
    END IF;

    LOOP
        EXIT WHEN v_to < p_start_date OR v_left <= 0;

        v_from := p_start_date;
        IF p_limit IS NOT NULL THEN
            -- The last day, reading backwards, by which the window holds
            -- v_window ledger rows, readable or not; a short window only means
            -- another round.
            SELECT max(c.d) INTO v_from
            FROM (SELECT g.usage_date AS d, sum(count(*)) OVER (ORDER BY g.usage_date DESC) AS n
                  FROM api.group_daily_usage g
                  WHERE g.usage_date BETWEEN p_start_date AND v_to
                    AND (p_workspace IS NULL OR g.workspace = p_workspace)
                    AND (v_filter_team IS NULL OR v_filter_team = ANY (g.team_ids))
                    AND (v_filter_units IS NULL OR g.org_unit_id = ANY (v_filter_units))
                    AND (NOT v_unassigned
                         OR (g.user_id IS NOT NULL
                             AND (g.org_unit_id IS NULL
                                  OR NOT EXISTS (SELECT 1 FROM api.org_units ou WHERE ou.id = g.org_unit_id))))
                    AND (p_user_id IS NULL OR g.user_id = p_user_id)
                    AND (p_service_account_id IS NULL OR g.service_account_id = p_service_account_id)
                  GROUP BY g.usage_date) c
            WHERE c.n >= v_window;
            v_from := COALESCE(v_from, p_start_date);
        END IF;

        RETURN QUERY
        WITH a AS (
            -- Only the attributes the dimensions need, so fewer rows get keys.
            SELECT
                r.usage_date,
                r.workspace AS ws,
                r.endpoint_type AS et,
                r.endpoint_name AS en,
                r.model_name AS m,
                CASE WHEN v_dims && ARRAY['user', 'consumer', 'breakdown'] THEN r.user_id END AS uid,
                CASE WHEN v_dims && ARRAY['application', 'department', 'consumer', 'breakdown']
                     THEN r.service_account_id END AS sa,
                CASE WHEN v_dims && ARRAY['department', 'breakdown'] THEN r.org_unit_id END AS ou,
                CASE WHEN 'team' = ANY (v_dims) THEN r.team_ids END AS teams,
                COALESCE(r.cache_read_tokens BETWEEN 0 AND r.prompt_tokens, FALSE) AS ok,
                count(*) AS n,
                sum(r.total_tokens) AS tt,
                sum(r.prompt_tokens) AS pt,
                sum(r.completion_tokens) AS ct,
                sum(r.cache_read_tokens) AS crt
            FROM api.readable_group_usage(
                v_from, v_to, p_workspace => p_workspace, p_team => p_team, p_org_unit => p_org_unit,
                p_user_id => p_user_id, p_service_account_id => p_service_account_id, p_direct => v_direct) r
            WHERE (p_endpoint_type IS NULL OR r.endpoint_type = p_endpoint_type)
              AND (p_endpoint_name IS NULL OR r.endpoint_name = p_endpoint_name)
              AND (p_model IS NULL OR r.model_name = p_model)
            GROUP BY 1, 2, 3, 4, 5, 6, 7, 8, 9, 10
        ), u AS MATERIALIZED (
            -- Once per OrgUnit: the lookup walks the tree.
            SELECT o.ou, api.cost_department_key(o.ou, v_parent) AS dep
            FROM (SELECT DISTINCT a.ou FROM a WHERE a.ou IS NOT NULL) o
        ), k AS (
            SELECT a.*, COALESCE(dk.key, '') AS sort_key, dk.key
            FROM a
            LEFT JOIN u ON u.ou = a.ou
            CROSS JOIN LATERAL unnest(api.cost_dimension_keys(
                p_dimension, a.usage_date, a.et, a.en, a.m, a.uid, a.sa, COALESCE(u.dep, '_none'), a.teams,
                v_by_consumer)) AS dk(key)
            WHERE p_within_dim IS NULL
               OR p_within_key = ANY (api.cost_dimension_keys(
                    p_within_dim, a.usage_date, a.et, a.en, a.m, a.uid, a.sa, COALESCE(u.dep, '_none'), a.teams,
                    v_by_consumer))
        ), lines AS (
            SELECT
                k.usage_date, k.ws, k.et, k.en, k.m, k.sort_key, k.key,
                sum(k.n) AS n, sum(k.tt) AS tt, sum(k.pt) AS pt, sum(k.ct) AS ct,
                sum(k.crt) FILTER (WHERE k.ok) AS crt,
                COALESCE(sum(k.n) FILTER (WHERE NOT k.ok), 0) AS bn,
                COALESCE(sum(k.tt) FILTER (WHERE NOT k.ok), 0) AS btt,
                COALESCE(sum(k.pt) FILTER (WHERE NOT k.ok), 0) AS bpt,
                COALESCE(sum(k.ct) FILTER (WHERE NOT k.ok), 0) AS bct
            FROM k
            WHERE v_after_date IS NULL
               OR k.usage_date < v_after_date
               OR (k.usage_date = v_after_date
                   AND (k.ws, k.et, k.en, k.m, k.sort_key)
                       > (p_after[2], p_after[3], p_after[4], p_after[5], p_after[6]))
            GROUP BY k.usage_date, k.ws, k.et, k.en, k.m, k.sort_key, k.key
            ORDER BY k.usage_date DESC, k.ws ASC, k.et ASC, k.en ASC, k.m ASC, k.sort_key ASC
            LIMIT v_left
        ), labels AS (
            SELECT d.key, api.cost_dimension_label(p_dimension, d.key) AS label
            FROM (SELECT DISTINCT l.key FROM lines l WHERE l.key IS NOT NULL) d
        )
        SELECT
            l.usage_date, l.ws, l.et, l.en, l.m, l.key, lb.label,
            l.n::BIGINT, l.tt::BIGINT, l.pt::BIGINT, l.ct::BIGINT, l.crt::BIGINT,
            l.bn::BIGINT, l.btt::BIGINT, l.bpt::BIGINT, l.bct::BIGINT
        FROM lines l
        LEFT JOIN labels lb ON lb.key = l.key
        ORDER BY l.usage_date DESC, l.ws ASC, l.et ASC, l.en ASC, l.m ASC, l.sort_key ASC;

        GET DIAGNOSTICS v_n = ROW_COUNT;
        IF v_n < v_left THEN
            v_window := LEAST(v_window * 4, 1000000000000);
        END IF;
        v_left := v_left - v_n;
        v_to := v_from - 1;
    END LOOP;
END;
$$;
