GRANT EXECUTE ON FUNCTION api.api_key_own_remaining(UUID, TEXT, TEXT, TEXT),
    api.user_group_token_pools(UUID) TO service_role;
GRANT SELECT, INSERT, UPDATE ON neutree_gateway.rate_limit_counters TO service_role;
