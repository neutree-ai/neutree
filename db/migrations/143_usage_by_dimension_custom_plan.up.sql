-- The optional filters make a generic plan scan every usage row; plpgsql
-- switches to one after five calls on a connection, and PostgREST reuses
-- connections. The setting also covers the helpers this function calls.
ALTER FUNCTION api.get_usage_by_dimension(DATE, DATE, UUID, TEXT, TEXT, TEXT, TEXT, UUID, UUID, BOOLEAN)
    SET plan_cache_mode = force_custom_plan;
