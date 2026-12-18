CREATE OR REPLACE FUNCTION api.billing_disable_deleted_endpoint()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_meta api.metadata;
    v_type TEXT := TG_ARGV[0];
    v_target RECORD;
    v_latest api.billing_price_versions;
BEGIN
    IF TG_OP = 'DELETE' THEN
        v_meta := OLD.metadata;
    ELSE
        v_meta := NEW.metadata;
    END IF;

    FOR v_target IN
        SELECT t.model
        FROM api.billing_metered_targets t
        WHERE t.workspace = v_meta.workspace AND t.endpoint_type = v_type AND t.endpoint_name = v_meta.name
        ORDER BY t.model
        FOR UPDATE
    LOOP
        SELECT v.* INTO v_latest
        FROM api.billing_price_versions v
        WHERE v.workspace = v_meta.workspace AND v.endpoint_type = v_type
          AND v.endpoint_name = v_meta.name AND v.model = v_target.model
        ORDER BY v.effective_from DESC, v.version DESC
        LIMIT 1;

        IF FOUND AND v_latest.enabled THEN
            PERFORM api.billing_append_version(
                v_meta.workspace, v_type, v_meta.name, v_target.model, NULL, NULL,
                NULL, NULL, NULL, NULL,
                GREATEST(v_latest.effective_from, api.billing_today() + 1), FALSE, NULL);
        END IF;
    END LOOP;

    RETURN NULL;
END;
$$;
