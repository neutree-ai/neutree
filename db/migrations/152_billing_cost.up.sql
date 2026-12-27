-- Cost queries: the usage the caller reads in the usage center, as token
-- totals per day, target and dimension key. The API server prices them, so
-- this migration has no prices in it. get_usage_by_dimension and the cost RPC
-- share one definition of the readable group_daily_usage rows.

-- ----------------------
-- Readable group usage
-- ----------------------

-- The group_daily_usage rows the caller reads: a key the caller reads
-- directly (direct), a deleted key whose recorded owner the caller reads, or
-- a row recorded under a Team or OrgUnit whose usage the caller reads. The
-- filters are those of get_usage_by_dimension and only narrow the rows:
-- p_direct without p_org_unit keeps the users' usage recorded under no
-- OrgUnit, or under one since deleted. p_skip_direct leaves out the direct
-- rows.
CREATE FUNCTION api.readable_group_usage(
    p_start_date DATE,
    p_end_date DATE,
    p_api_key_id UUID DEFAULT NULL,
    p_workspace TEXT DEFAULT NULL,
    p_team TEXT DEFAULT NULL,
    p_org_unit TEXT DEFAULT NULL,
    p_user_id UUID DEFAULT NULL,
    p_service_account_id UUID DEFAULT NULL,
    p_direct BOOLEAN DEFAULT FALSE,
    p_skip_direct BOOLEAN DEFAULT FALSE
)
RETURNS TABLE (
    usage_date DATE,
    api_key_id UUID,
    user_id UUID,
    service_account_id UUID,
    org_unit_id INTEGER,
    team_ids INTEGER[],
    workspace TEXT,
    endpoint_type TEXT,
    endpoint_name TEXT,
    model_name TEXT,
    total_tokens BIGINT,
    prompt_tokens BIGINT,
    completion_tokens BIGINT,
    cache_read_tokens BIGINT,
    cache_creation_tokens BIGINT,
    reasoning_tokens BIGINT,
    cost_usd NUMERIC,
    direct BOOLEAN
)
LANGUAGE plpgsql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
-- The optional filters make a generic plan scan everything; plpgsql switches
-- to one after five calls on a connection.
SET plan_cache_mode = force_custom_plan
AS $$
DECLARE
    v_uid UUID := auth.uid();
    v_direct BOOLEAN := COALESCE(p_direct, FALSE);
    -- Users' usage under no OrgUnit, or under one since deleted.
    v_unassigned BOOLEAN := v_direct AND p_org_unit IS NULL;
    -- Teams and OrgUnits whose usage the caller reads.
    v_teams INTEGER[] := api.readable_usage_team_ids(v_uid);
    v_units INTEGER[] := api.readable_usage_org_unit_ids(v_uid);
    -- NULL = no filter; an unknown name matches no row.
    v_filter_team INTEGER := api.usage_filter_team_id(p_team);
    v_filter_units INTEGER[] := api.usage_filter_org_unit_ids(p_org_unit, v_direct);
BEGIN
    RETURN QUERY
    WITH g AS (
        SELECT u.*
        FROM api.group_daily_usage u
        WHERE u.api_key_id IS NOT NULL
          AND u.usage_date BETWEEN p_start_date AND p_end_date
          AND (p_api_key_id IS NULL OR u.api_key_id = p_api_key_id)
          AND (p_workspace IS NULL OR u.workspace = p_workspace)
          AND (v_filter_team IS NULL OR v_filter_team = ANY (u.team_ids))
          AND (v_filter_units IS NULL OR u.org_unit_id = ANY (v_filter_units))
          AND (NOT v_unassigned
               OR (u.user_id IS NOT NULL
                   AND (u.org_unit_id IS NULL
                        OR NOT EXISTS (SELECT 1 FROM api.org_units ou WHERE ou.id = u.org_unit_id))))
          AND (p_user_id IS NULL OR u.user_id = p_user_id)
          AND (p_service_account_id IS NULL OR u.service_account_id = p_service_account_id)
    ), keys AS MATERIALIZED (
        SELECT
            ak.id,
            api.can_read_key_usage(ak.user_id, ak.service_account_id, (ak.metadata).workspace) AS readable
        FROM api.api_keys ak
        WHERE (p_api_key_id IS NULL OR ak.id = p_api_key_id)
          AND (p_user_id IS NULL OR ak.user_id = p_user_id)
          AND (p_service_account_id IS NULL OR ak.service_account_id = p_service_account_id)
          AND ak.id IN (SELECT g.api_key_id FROM g)
    ), deleted_keys AS MATERIALIZED (
        -- A key's rows share one owner and workspace: checked once per key.
        SELECT d.api_key_id
        FROM (SELECT DISTINCT ON (g.api_key_id) g.api_key_id, g.user_id, g.service_account_id, g.workspace
              FROM g) d
        WHERE NOT EXISTS (SELECT 1 FROM keys k WHERE k.id = d.api_key_id)
          AND api.can_read_key_usage(d.user_id, d.service_account_id, d.workspace)
    )
    SELECT
        g.usage_date,
        g.api_key_id,
        g.user_id,
        g.service_account_id,
        g.org_unit_id,
        g.team_ids,
        g.workspace,
        g.endpoint_type,
        g.endpoint_name,
        g.model_name,
        g.total_tokens,
        g.prompt_tokens,
        g.completion_tokens,
        g.cache_read_tokens,
        g.cache_creation_tokens,
        g.reasoning_tokens,
        g.cost_usd,
        COALESCE(k.readable, FALSE)
    FROM g
    LEFT JOIN keys k ON k.id = g.api_key_id
    WHERE CASE
        WHEN k.readable IS TRUE THEN NOT p_skip_direct
        ELSE g.api_key_id IN (SELECT dk.api_key_id FROM deleted_keys dk)
             OR g.team_ids && v_teams
             OR COALESCE(g.org_unit_id = ANY (v_units), FALSE)
    END;
END;
$$;

-- ----------------------
-- Usage by key
-- ----------------------

-- Same parameters, result and visibility as migration 151; the group rows now
-- come from api.readable_group_usage. Unscoped, a directly readable key is
-- still read from api_daily_usage, history included.
CREATE OR REPLACE FUNCTION api.get_usage_by_dimension(
    p_start_date DATE,
    p_end_date DATE,
    p_api_key_id UUID DEFAULT NULL,
    p_endpoint_name TEXT DEFAULT NULL,
    p_workspace TEXT DEFAULT NULL,
    p_team TEXT DEFAULT NULL,
    p_org_unit TEXT DEFAULT NULL,
    p_user_id UUID DEFAULT NULL,
    p_service_account_id UUID DEFAULT NULL,
    p_direct BOOLEAN DEFAULT FALSE
)
RETURNS TABLE (
    date DATE,
    api_key_id UUID,
    api_key_name TEXT,
    api_key_display_name TEXT,
    api_key_description TEXT,
    endpoint_type TEXT,
    endpoint_name TEXT,
    model_name TEXT,
    workspace TEXT,
    usage BIGINT,
    prompt_tokens BIGINT,
    completion_tokens BIGINT,
    cache_read_tokens BIGINT,
    cache_creation_tokens BIGINT,
    reasoning_tokens BIGINT,
    cost_usd NUMERIC
)
SECURITY DEFINER
LANGUAGE plpgsql
-- Kept from 143: CREATE OR REPLACE resets the function's settings.
SET plan_cache_mode = force_custom_plan
AS $$
DECLARE
    -- p_direct without p_org_unit is a scope too: the users under no OrgUnit.
    v_scoped BOOLEAN := p_team IS NOT NULL OR p_org_unit IS NOT NULL OR COALESCE(p_direct, FALSE);
BEGIN
    RETURN QUERY
    WITH h AS (
        SELECT r.*
        FROM api.readable_group_usage(
            p_start_date, p_end_date, p_api_key_id, NULL, p_team, p_org_unit,
            p_user_id, p_service_account_id, p_direct,
            -- Unscoped, directly readable keys come from api_daily_usage below.
            p_skip_direct => NOT v_scoped) r
    ), keys AS MATERIALIZED (
        -- Scoped reads use group rows only, so only their keys are needed.
        SELECT
            ak.id,
            (ak.metadata).name AS key_name,
            (ak.metadata).display_name AS key_display_name,
            (ak.spec).description AS key_description,
            (ak.metadata).workspace AS key_workspace,
            api.can_read_key_usage(ak.user_id, ak.service_account_id, (ak.metadata).workspace) AS readable
        FROM api.api_keys ak
        WHERE (p_api_key_id IS NULL OR ak.id = p_api_key_id)
          AND (p_user_id IS NULL OR ak.user_id = p_user_id)
          AND (p_service_account_id IS NULL OR ak.service_account_id = p_service_account_id)
          AND (NOT v_scoped OR ak.id IN (SELECT h.api_key_id FROM h))
    ), old_dimension_data AS (
        SELECT
            (u.spec).usage_date,
            (u.spec).api_key_id,
            k.key_name,
            k.key_display_name,
            k.key_description,
            NULL::text AS endpoint_type,
            kv.key AS endpoint_name,
            NULL::text AS model_name,
            COALESCE((u.metadata).workspace, k.key_workspace, 'unknown') AS workspace,
            (kv.value)::bigint AS dimension_usage,
            NULL::bigint AS p_tokens,
            NULL::bigint AS c_tokens,
            NULL::bigint AS cr_tokens,
            NULL::bigint AS cc_tokens,
            NULL::bigint AS r_tokens,
            NULL::numeric AS cost
        FROM api.api_daily_usage u
        JOIN keys k ON (u.spec).api_key_id = k.id,
             jsonb_each((u.spec).dimensional_usage) kv
        WHERE NOT v_scoped
          AND k.readable IS TRUE
          AND (u.spec).usage_date BETWEEN p_start_date AND p_end_date
          AND (u.spec).detailed_dimensional_usage IS NULL
    ), new_dimension_data AS (
        SELECT
            (u.spec).usage_date,
            (u.spec).api_key_id,
            k.key_name,
            k.key_display_name,
            k.key_description,
            split_part(kv.key, '|', 1) AS endpoint_type,
            split_part(kv.key, '|', 2) AS endpoint_name,
            NULLIF(split_part(kv.key, '|', 3), '') AS model_name,
            COALESCE((u.metadata).workspace, k.key_workspace, 'unknown') AS workspace,
            (kv.value->>'total')::bigint AS dimension_usage,
            (kv.value->>'prompt')::bigint AS p_tokens,
            (kv.value->>'completion')::bigint AS c_tokens,
            (kv.value->>'cache_read')::bigint AS cr_tokens,
            (kv.value->>'cache_creation')::bigint AS cc_tokens,
            (kv.value->>'reasoning')::bigint AS r_tokens,
            (kv.value->>'cost_usd')::numeric AS cost
        FROM api.api_daily_usage u
        JOIN keys k ON (u.spec).api_key_id = k.id,
             jsonb_each((u.spec).detailed_dimensional_usage) kv
        WHERE NOT v_scoped
          AND k.readable IS TRUE
          AND (u.spec).usage_date BETWEEN p_start_date AND p_end_date
          AND (u.spec).detailed_dimensional_usage IS NOT NULL
    ), group_data AS (
        SELECT
            h.usage_date,
            h.api_key_id,
            k.key_name,
            k.key_display_name,
            k.key_description,
            NULLIF(h.endpoint_type, '') AS endpoint_type,
            h.endpoint_name,
            NULLIF(h.model_name, '') AS model_name,
            h.workspace,
            SUM(h.total_tokens)::bigint AS dimension_usage,
            SUM(h.prompt_tokens)::bigint AS p_tokens,
            SUM(h.completion_tokens)::bigint AS c_tokens,
            SUM(h.cache_read_tokens)::bigint AS cr_tokens,
            SUM(h.cache_creation_tokens)::bigint AS cc_tokens,
            SUM(h.reasoning_tokens)::bigint AS r_tokens,
            SUM(h.cost_usd) AS cost
        FROM h
        LEFT JOIN keys k ON k.id = h.api_key_id
        GROUP BY h.usage_date, h.api_key_id, k.key_name, k.key_display_name, k.key_description,
                 h.endpoint_type, h.endpoint_name, h.model_name, h.workspace
    ), dimension_data AS (
        SELECT * FROM old_dimension_data
        UNION ALL
        SELECT * FROM new_dimension_data
        UNION ALL
        SELECT * FROM group_data
    )
    SELECT
        d.usage_date,
        d.api_key_id,
        d.key_name,
        d.key_display_name,
        d.key_description,
        d.endpoint_type,
        d.endpoint_name,
        d.model_name,
        d.workspace,
        d.dimension_usage,
        d.p_tokens,
        d.c_tokens,
        d.cr_tokens,
        d.cc_tokens,
        d.r_tokens,
        d.cost
    FROM dimension_data d
    WHERE (p_endpoint_name IS NULL OR d.endpoint_name = p_endpoint_name)
      AND (p_workspace IS NULL OR d.workspace = p_workspace)
    ORDER BY d.usage_date DESC, d.api_key_id, d.endpoint_name;
END;
$$;

-- ----------------------
-- Cost dimensions
-- ----------------------

-- The Teams of a row by name, or '_none'. Names and ids never start with
-- '_', so '_none' and '_app' cannot clash with a key.
CREATE FUNCTION api.cost_team_keys(p_team_ids INTEGER[])
RETURNS TEXT[]
LANGUAGE sql
STABLE
SET search_path = pg_catalog
AS $$
    SELECT COALESCE(
        NULLIF(ARRAY(SELECT (t.metadata).name FROM api.teams t WHERE t.id = ANY (p_team_ids) ORDER BY 1), '{}'),
        ARRAY['_none']);
$$;

-- The OrgUnit a usage row counts toward, one level below p_parent: the top
-- OrgUnit without a parent, else the child of p_parent on the recorded
-- OrgUnit's path, or '_direct' for usage recorded under p_parent itself.
-- '_none' for no OrgUnit (or one deleted).
CREATE FUNCTION api.cost_department_key(p_org_unit_id INTEGER, p_parent INTEGER)
RETURNS TEXT
LANGUAGE sql
STABLE
SET search_path = pg_catalog
AS $$
    SELECT COALESCE((
        SELECT CASE WHEN ou.id = p_parent THEN '_direct' ELSE (s.metadata).name END
        FROM api.org_units ou
        CROSS JOIN LATERAL (SELECT api.org_unit_ancestor_ids(ou.path) AS ids) a
        LEFT JOIN api.org_units s
          ON s.id = a.ids[CASE WHEN p_parent IS NULL THEN 1 ELSE array_position(a.ids, p_parent) + 1 END]
        WHERE ou.id = p_org_unit_id), '_none');
$$;

-- Who made a usage row: 'app:<id>', 'user:<id>' or '_none'.
CREATE FUNCTION api.cost_consumer_key(p_user_id UUID, p_service_account_id UUID)
RETURNS TEXT
LANGUAGE sql
IMMUTABLE
AS $$
    SELECT COALESCE(
        'app:'::TEXT OPERATOR(pg_catalog.||) p_service_account_id::TEXT,
        'user:'::TEXT OPERATOR(pg_catalog.||) p_user_id::TEXT,
        '_none');
$$;

-- The next level below the queried scope, in entries that do not overlap: a
-- Team into its users and applications, and the users under no OrgUnit into
-- themselves (p_by_consumer); an OrgUnit into its child OrgUnits
-- ('unit:<name>') and its direct users; no scope into the top OrgUnits, the
-- usage under none ('_none') and the applications ('_app'). p_department is the
-- row's api.cost_department_key. No SET clause, so it is inlined.
CREATE FUNCTION api.cost_breakdown_key(
    p_user_id UUID,
    p_service_account_id UUID,
    p_department TEXT,
    p_by_consumer BOOLEAN
)
RETURNS TEXT
LANGUAGE sql
STABLE
AS $$
    SELECT CASE
        WHEN p_by_consumer THEN api.cost_consumer_key(p_user_id, p_service_account_id)
        WHEN p_service_account_id IS NOT NULL THEN '_app'
        WHEN p_department OPERATOR(pg_catalog.=) '_direct' THEN api.cost_consumer_key(p_user_id, NULL)
        WHEN p_department OPERATOR(pg_catalog.=) '_none' THEN '_none'
        ELSE 'unit:' OPERATOR(pg_catalog.||) p_department
    END;
$$;

-- The keys a usage row has in a cost dimension. Application usage belongs to
-- no department ('_app'). p_department is the row's api.cost_department_key,
-- computed once per OrgUnit by the caller, and p_by_consumer whether the
-- query is scoped to a Team or to the users under no OrgUnit; they set the
-- department and breakdown keys. A row may carry several Teams, so Team sums
-- can exceed the total. No SET clause and no sub-select, so it is inlined: it
-- runs once per row.
CREATE FUNCTION api.cost_dimension_keys(
    p_dimension TEXT,
    p_date DATE,
    p_endpoint_type TEXT,
    p_endpoint_name TEXT,
    p_model TEXT,
    p_user_id UUID,
    p_service_account_id UUID,
    p_department TEXT,
    p_team_ids INTEGER[],
    p_by_consumer BOOLEAN
)
RETURNS TEXT[]
LANGUAGE sql
STABLE
AS $$
    SELECT CASE p_dimension
        WHEN 'date' THEN ARRAY[pg_catalog.to_char(p_date, 'YYYY-MM-DD')]
        WHEN 'model' THEN ARRAY[p_model]
        WHEN 'endpoint' THEN ARRAY[p_endpoint_type OPERATOR(pg_catalog.||) '/' OPERATOR(pg_catalog.||) p_endpoint_name]
        WHEN 'user' THEN ARRAY[COALESCE(p_user_id::TEXT, '_none')]
        WHEN 'application' THEN ARRAY[COALESCE(p_service_account_id::TEXT, '_none')]
        WHEN 'team' THEN api.cost_team_keys(p_team_ids)
        WHEN 'department' THEN ARRAY[CASE
            WHEN p_service_account_id IS NOT NULL THEN '_app'
            ELSE p_department
        END]
        WHEN 'consumer' THEN ARRAY[api.cost_consumer_key(p_user_id, p_service_account_id)]
        WHEN 'breakdown' THEN ARRAY[api.cost_breakdown_key(
            p_user_id, p_service_account_id, p_department, p_by_consumer)]
        ELSE ARRAY[NULL::TEXT]
    END;
$$;

-- The display name of a key; NULL for the '_none', '_app' and '_direct'
-- groups and for a member, application, Team or OrgUnit that no longer
-- exists. A consumer or breakdown key names its kind before the ':'.
CREATE FUNCTION api.cost_dimension_label(p_dimension TEXT, p_key TEXT)
RETURNS TEXT
LANGUAGE sql
STABLE
SET search_path = pg_catalog
AS $$
    SELECT CASE
        WHEN k.dim IN ('user', 'application', 'team', 'department') AND k.key IN ('_none', '_app', '_direct') THEN NULL
        WHEN k.dim IN ('consumer', 'breakdown') THEN NULL
        WHEN k.dim = 'user' THEN (
            SELECT COALESCE(NULLIF((p.metadata).display_name, ''), (p.metadata).name, (p.spec).email)
            FROM api.user_profiles p WHERE p.id = k.key::UUID)
        WHEN k.dim = 'application' THEN (
            SELECT COALESCE(NULLIF((s.metadata).display_name, ''), (s.metadata).name)
            FROM api.service_accounts s WHERE s.id = k.key::UUID)
        WHEN k.dim = 'team' THEN (
            SELECT COALESCE(NULLIF((t.metadata).display_name, ''), (t.metadata).name)
            FROM api.teams t WHERE (t.metadata).name = k.key)
        WHEN k.dim = 'department' THEN (
            SELECT COALESCE(NULLIF((o.metadata).display_name, ''), (o.metadata).name)
            FROM api.org_units o WHERE (o.metadata).name = k.key)
        ELSE k.key
    END
    FROM (
        SELECT
            CASE
                WHEN p_dimension NOT IN ('consumer', 'breakdown') THEN p_dimension
                WHEN starts_with(p_key, 'user:') THEN 'user'
                WHEN starts_with(p_key, 'app:') THEN 'application'
                WHEN starts_with(p_key, 'unit:') THEN 'department'
                ELSE p_dimension
            END AS dim,
            CASE
                WHEN p_dimension IN ('consumer', 'breakdown') THEN substr(p_key, strpos(p_key, ':') + 1)
                ELSE p_key
            END AS key
    ) k;
$$;

-- ----------------------
-- Cost RPCs
-- ----------------------

-- Token totals per line: day, target and key of p_dimension (NULL: no key),
-- over the rows get_usage_by_dimension lets the caller read, in line order.
-- p_within_dim and p_within_key keep the rows with that key (a drill-down).
-- p_team, p_org_unit, p_direct, p_user_id and p_service_account_id scope the
-- usage as they do in get_usage_by_dimension; they only narrow what the
-- caller reads. p_direct without p_org_unit keeps the users' usage recorded
-- under no OrgUnit, or under one since deleted. p_org_unit also sets the
-- level of the department and breakdown keys.
-- cache_read_tokens sums the rows with a usable cache-hit count; bad_cache_*
-- are the rows whose count is missing or above the prompt count, which are
-- priced without the cache price. Included in the totals.
--
-- p_limit pages the lines; p_after is the last line of the previous page
-- (date, workspace, endpoint_type, endpoint_name, model, dim_key or ''). A
-- page reads only the days it needs: windows of about p_limit ledger rows,
-- from the day of p_after on, until the page is full or the range ends.
CREATE FUNCTION api.get_cost_usage(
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
    v_from DATE := p_start_date;
    v_to DATE;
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

    IF p_after IS NOT NULL THEN
        v_after_date := p_after[1]::DATE;
        v_from := GREATEST(v_from, v_after_date);
    END IF;

    LOOP
        EXIT WHEN v_from > p_end_date OR v_left <= 0;

        v_to := p_end_date;
        IF p_limit IS NOT NULL THEN
            -- The first day by which the window holds v_window ledger rows,
            -- readable or not; a short window only means another round.
            SELECT min(c.d) INTO v_to
            FROM (SELECT g.usage_date AS d, sum(count(*)) OVER (ORDER BY g.usage_date) AS n
                  FROM api.group_daily_usage g
                  WHERE g.usage_date BETWEEN v_from AND p_end_date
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
            v_to := COALESCE(v_to, p_end_date);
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
               OR (k.usage_date, k.ws, k.et, k.en, k.m, k.sort_key)
                  > (v_after_date, p_after[2], p_after[3], p_after[4], p_after[5], p_after[6])
            GROUP BY k.usage_date, k.ws, k.et, k.en, k.m, k.sort_key, k.key
            ORDER BY k.usage_date, k.ws, k.et, k.en, k.m, k.sort_key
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
        ORDER BY l.usage_date, l.ws, l.et, l.en, l.m, l.sort_key;

        GET DIAGNOSTICS v_n = ROW_COUNT;
        IF v_n < v_left THEN
            v_window := LEAST(v_window * 4, 1000000000000);
        END IF;
        v_left := v_left - v_n;
        v_from := v_to + 1;
    END LOOP;
END;
$$;

-- The last day with usage the caller reads in a scope, for the empty state of
-- a range with none. The scope parameters are those of get_cost_usage.
CREATE FUNCTION api.get_cost_last_usage_date(
    p_workspace TEXT DEFAULT NULL,
    p_team TEXT DEFAULT NULL,
    p_org_unit TEXT DEFAULT NULL,
    p_direct BOOLEAN DEFAULT FALSE,
    p_user_id UUID DEFAULT NULL,
    p_service_account_id UUID DEFAULT NULL
)
RETURNS DATE
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
    SELECT max(r.usage_date)
    FROM api.readable_group_usage(
        '-infinity'::DATE, 'infinity'::DATE, p_workspace => p_workspace, p_team => p_team,
        p_org_unit => p_org_unit, p_user_id => p_user_id, p_service_account_id => p_service_account_id,
        p_direct => p_direct) r;
$$;

REVOKE ALL ON FUNCTION api.readable_group_usage(DATE, DATE, UUID, TEXT, TEXT, TEXT, UUID, UUID, BOOLEAN, BOOLEAN) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.cost_dimension_keys(TEXT, DATE, TEXT, TEXT, TEXT, UUID, UUID, TEXT, INTEGER[], BOOLEAN) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.cost_breakdown_key(UUID, UUID, TEXT, BOOLEAN) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.cost_consumer_key(UUID, UUID) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.cost_team_keys(INTEGER[]) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.cost_department_key(INTEGER, INTEGER) FROM PUBLIC;
REVOKE ALL ON FUNCTION api.cost_dimension_label(TEXT, TEXT) FROM PUBLIC;
