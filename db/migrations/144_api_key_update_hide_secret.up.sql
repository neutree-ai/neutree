-- Return the updated key without status.sk_value: these RPCs are reachable by
-- anyone who may update the key, and the key is shown only at creation.
-- Bodies are otherwise those of 132. The status is copied out and back because
-- PostgreSQL 13 cannot assign a field of a composite field in place.

CREATE OR REPLACE FUNCTION api.set_api_key_limits(p_id UUID, p_limits JSONB)
RETURNS api.api_keys SECURITY DEFINER LANGUAGE plpgsql AS $$
DECLARE v_result api.api_keys; v_status api.api_key_status;
BEGIN
    PERFORM api.validate_api_key_limits(p_limits);
    UPDATE api.api_keys k
    SET spec = ROW(
        COALESCE((p_limits #>> '{token_quota,limit}')::bigint, 0),
        (k.spec).expires_in,
        p_limits,
        (k.spec).project_id,
        (k.spec).description
    )::api.api_key_spec
    WHERE k.id = p_id
      AND api.can_act_on_api_key(k.user_id, k.service_account_id, 'service_account:update')
    RETURNING * INTO v_result;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'API key not found or not owned by caller';
    END IF;
    IF NOT (v_result.status IS NULL) THEN
        v_status := v_result.status;
        v_status.sk_value := NULL;
        v_result.status := v_status;
    END IF;
    RETURN v_result;
END;
$$;

CREATE OR REPLACE FUNCTION api.update_api_key_configuration(
    p_api_key_id UUID,
    p_project_id UUID,
    p_limits JSONB,
    p_display_name TEXT,
    p_description TEXT
) RETURNS api.api_keys LANGUAGE plpgsql SECURITY DEFINER AS $$
DECLARE v_key api.api_keys; v_workspace TEXT; v_status api.api_key_status;
BEGIN
    SELECT * INTO v_key
    FROM api.api_keys
    WHERE id = p_api_key_id
      AND api.can_act_on_api_key(user_id, service_account_id, 'service_account:update');
    IF NOT FOUND THEN
        RAISE EXCEPTION 'API key not found or permission denied' USING ERRCODE = '42501';
    END IF;

    IF p_display_name IS NULL OR length(trim(p_display_name)) = 0 THEN
        RAISE EXCEPTION 'API key display name is required' USING ERRCODE = '22023';
    END IF;

    v_workspace := (v_key.metadata).workspace;
    IF p_project_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM api.api_key_projects
        WHERE id = p_project_id
          AND user_id = auth.uid()
          AND (metadata).workspace = v_workspace
    ) THEN
        RAISE EXCEPTION 'Project must belong to the API key workspace' USING ERRCODE = '22023';
    END IF;

    UPDATE api.api_keys
    SET metadata = ROW(
            (metadata).name,
            trim(p_display_name),
            (metadata).workspace,
            (metadata).deletion_timestamp,
            (metadata).creation_timestamp,
            now(),
            (metadata).labels,
            (metadata).annotations
        )::api.metadata,
        spec = ROW(
            (spec).quota, (spec).expires_in, (spec).limits,
            p_project_id, COALESCE(p_description, '')
        )::api.api_key_spec
    WHERE id = p_api_key_id;
    -- NULL means "leave the limits alone". Coalescing to '{}' instead made an
    -- omitted argument wipe every limit, reset the quota to 0 and drop the
    -- disabled flag.
    IF p_limits IS NOT NULL THEN
        PERFORM api.set_api_key_limits(p_api_key_id, p_limits);
    END IF;
    SELECT * INTO v_key FROM api.api_keys WHERE id = p_api_key_id;
    IF NOT (v_key.status IS NULL) THEN
        v_status := v_key.status;
        v_status.sk_value := NULL;
        v_key.status := v_status;
    END IF;
    RETURN v_key;
END;
$$;
