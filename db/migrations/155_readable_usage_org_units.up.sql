-- The OrgUnits the caller may open as a usage scope. The usage pages build
-- their department tree from it: a usage reader without org_unit:read reads
-- no org_units row, yet get_usage_by_group returns those OrgUnits' usage.
-- A global workspace:usage-read reads every OrgUnit, as in get_usage_by_group.
CREATE FUNCTION api.get_readable_usage_org_units()
RETURNS TABLE (
    id INTEGER,
    api_version TEXT,
    kind TEXT,
    metadata api.metadata,
    spec api.org_unit_spec,
    status api.org_status,
    path TEXT
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
    SELECT u.id, u.api_version, u.kind, u.metadata, u.spec, u.status, u.path
    FROM api.org_units u
    WHERE (u.metadata).deletion_timestamp IS NULL
      AND ((SELECT api.has_permission(auth.uid(), 'workspace:usage-read', NULL)) IS TRUE
           OR u.id = ANY ((SELECT api.readable_usage_org_unit_ids(auth.uid()))::INTEGER[]))
    ORDER BY u.id;
$$;
