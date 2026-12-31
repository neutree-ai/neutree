-- Names of the API keys the caller may read the usage of (NEU-1127), for
-- clients that label or filter by key. The RLS policy on api.api_keys shows
-- fewer keys, but whole rows; this RPC must return identity columns only.
--
-- p_workspace NULL = every workspace. A soft-deleted key keeps its name until
-- its row is gone, as in get_usage_by_dimension.
CREATE FUNCTION api.get_api_key_names(p_workspace TEXT DEFAULT NULL)
RETURNS TABLE (
    id UUID,
    workspace TEXT,
    name TEXT,
    display_name TEXT
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
    -- The rule depends on the owner and the workspace only, so it runs once per
    -- pair. MATERIALIZED keeps the planner from pushing it down to every key.
    WITH owners AS MATERIALIZED (
        SELECT array_agg(ak.id) AS key_ids,
               api.can_read_key_usage(ak.user_id, ak.service_account_id, (ak.metadata).workspace) AS readable
        FROM api.api_keys ak
        WHERE p_workspace IS NULL OR (ak.metadata).workspace = p_workspace
        GROUP BY ak.user_id, ak.service_account_id, (ak.metadata).workspace
    )
    SELECT ak.id, (ak.metadata).workspace, (ak.metadata).name, (ak.metadata).display_name
    FROM owners o
    CROSS JOIN LATERAL unnest(o.key_ids) AS k(id)
    JOIN api.api_keys ak ON ak.id = k.id
    WHERE o.readable
    ORDER BY (ak.metadata).workspace, (ak.metadata).name, ak.id;
$$;

REVOKE ALL ON FUNCTION api.get_api_key_names(TEXT) FROM PUBLIC, anonymous;
GRANT EXECUTE ON FUNCTION api.get_api_key_names(TEXT) TO api_user;
