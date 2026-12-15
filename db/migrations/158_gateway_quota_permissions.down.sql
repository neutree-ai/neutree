REVOKE EXECUTE ON FUNCTION api.api_key_own_remaining(UUID, TEXT, TEXT, TEXT),
    api.user_group_token_pools(UUID) FROM service_role;
REVOKE SELECT, INSERT, UPDATE ON neutree_gateway.rate_limit_counters FROM service_role;
