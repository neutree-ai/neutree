SELECT api.update_admin_permissions();

CREATE TABLE api.gateway_policies (
    id BIGSERIAL PRIMARY KEY,
    scope_type TEXT NOT NULL,
    workspace TEXT CHECK (workspace <> ''),
    target_kind TEXT CHECK (target_kind IN ('endpoint', 'external-endpoint')),
    target_name TEXT CHECK (target_name <> ''),
    chain JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (
        (scope_type = 'global' AND workspace IS NULL AND target_kind IS NULL AND target_name IS NULL)
        OR (scope_type = 'workspace' AND workspace IS NOT NULL AND target_kind IS NULL AND target_name IS NULL)
        OR (scope_type = 'route' AND workspace IS NOT NULL AND target_kind IS NOT NULL AND target_name IS NOT NULL)
    )
);

CREATE UNIQUE INDEX gateway_policies_scope_unique ON api.gateway_policies
    (scope_type, (COALESCE(workspace, '')), (COALESCE(target_kind, '')), (COALESCE(target_name, '')));

ALTER TABLE api.gateway_policies ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON api.gateway_policies FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON SEQUENCE api.gateway_policies_id_seq FROM PUBLIC, anonymous, api_user;
GRANT SELECT, INSERT, UPDATE, DELETE ON api.gateway_policies TO service_role;
GRANT USAGE ON SEQUENCE api.gateway_policies_id_seq TO service_role;

-- Always update the intent before its compiled configuration in the same transaction.
CREATE FUNCTION api.upsert_gateway_policy(
    p_scope_type TEXT, p_workspace TEXT, p_target_kind TEXT, p_target_name TEXT, p_scope_key TEXT,
    p_chain JSONB, p_compiled_chain JSONB
) RETURNS JSONB LANGUAGE plpgsql AS $$
DECLARE
    saved api.gateway_policies;
BEGIN
    INSERT INTO api.gateway_policies AS p (scope_type, workspace, target_kind, target_name, chain)
    VALUES (p_scope_type, p_workspace, p_target_kind, p_target_name, p_chain)
    ON CONFLICT (scope_type, (COALESCE(workspace, '')), (COALESCE(target_kind, '')), (COALESCE(target_name, '')))
    DO UPDATE SET chain = EXCLUDED.chain, updated_at = now()
    WHERE p.chain IS DISTINCT FROM EXCLUDED.chain
    RETURNING * INTO saved;

    IF NOT FOUND THEN
        SELECT * INTO STRICT saved FROM api.gateway_policies
        WHERE scope_type = p_scope_type AND workspace IS NOT DISTINCT FROM p_workspace
          AND target_kind IS NOT DISTINCT FROM p_target_kind AND target_name IS NOT DISTINCT FROM p_target_name;
    END IF;

    PERFORM api.upsert_gateway_config_entry('policy', p_scope_key, p_compiled_chain);
    RETURN to_jsonb(saved);
END;
$$;

CREATE FUNCTION api.reconcile_gateway_policy(
    p_scope_type TEXT, p_workspace TEXT, p_target_kind TEXT, p_target_name TEXT, p_scope_key TEXT,
    p_expected_chain JSONB, p_compiled_chain JSONB
) RETURNS BOOLEAN LANGUAGE plpgsql AS $$
BEGIN
    PERFORM 1 FROM api.gateway_policies
    WHERE scope_type = p_scope_type AND workspace IS NOT DISTINCT FROM p_workspace
      AND target_kind IS NOT DISTINCT FROM p_target_kind AND target_name IS NOT DISTINCT FROM p_target_name
      AND chain IS NOT DISTINCT FROM p_expected_chain
    FOR UPDATE;

    IF NOT FOUND THEN
        RETURN FALSE;
    END IF;

    PERFORM api.upsert_gateway_config_entry('policy', p_scope_key, p_compiled_chain);
    RETURN TRUE;
END;
$$;

CREATE FUNCTION api.delete_gateway_policy(
    p_scope_type TEXT, p_workspace TEXT, p_target_kind TEXT, p_target_name TEXT, p_scope_key TEXT
) RETURNS VOID LANGUAGE plpgsql AS $$
BEGIN
    DELETE FROM api.gateway_policies
    WHERE scope_type = p_scope_type AND workspace IS NOT DISTINCT FROM p_workspace
      AND target_kind IS NOT DISTINCT FROM p_target_kind AND target_name IS NOT DISTINCT FROM p_target_name;

    PERFORM api.delete_gateway_config_entry('policy', p_scope_key);
END;
$$;

CREATE FUNCTION api.delete_workspace_gateway_policies(p_workspace TEXT)
RETURNS VOID LANGUAGE plpgsql AS $$
BEGIN
    IF NULLIF(p_workspace, '') IS NULL THEN
        RAISE EXCEPTION 'workspace is required' USING ERRCODE = '22023';
    END IF;

    DELETE FROM api.gateway_policies WHERE workspace = p_workspace;
    DELETE FROM neutree_gateway.config_entries
    WHERE resource = 'policy'
      AND (key = 'workspace:' || p_workspace
           OR starts_with(key, 'route:/workspace/' || p_workspace || '/'));
END;
$$;

REVOKE ALL ON FUNCTION api.upsert_gateway_policy(TEXT, TEXT, TEXT, TEXT, TEXT, JSONB, JSONB) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.reconcile_gateway_policy(TEXT, TEXT, TEXT, TEXT, TEXT, JSONB, JSONB) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.delete_gateway_policy(TEXT, TEXT, TEXT, TEXT, TEXT) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.delete_workspace_gateway_policies(TEXT) FROM PUBLIC, anonymous, api_user;
GRANT EXECUTE ON FUNCTION api.upsert_gateway_policy(TEXT, TEXT, TEXT, TEXT, TEXT, JSONB, JSONB) TO service_role;
GRANT EXECUTE ON FUNCTION api.reconcile_gateway_policy(TEXT, TEXT, TEXT, TEXT, TEXT, JSONB, JSONB) TO service_role;
GRANT EXECUTE ON FUNCTION api.delete_gateway_policy(TEXT, TEXT, TEXT, TEXT, TEXT) TO service_role;
GRANT EXECUTE ON FUNCTION api.delete_workspace_gateway_policies(TEXT) TO service_role;
