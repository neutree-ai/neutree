-- A deleted endpoint is unpriced from the day after its deletion, also over
-- versions dated later than that day. Each day a version may start on from
-- tomorrow onward (tomorrow itself and every later effective_from of the
-- target) gets a disabled version unless that day already resolves to a
-- disabled one. A target that already resolves to disabled on all those days
-- gets nothing, so the second of the soft-delete and hard-delete events is a
-- no-op.
CREATE OR REPLACE FUNCTION api.billing_disable_deleted_endpoint()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_meta api.metadata;
    v_type TEXT := TG_ARGV[0];
    v_tomorrow DATE := api.billing_today() + 1;
    v_target RECORD;
    v_day DATE;
    v_enabled BOOLEAN;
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
        -- The price in force can change only on these days.
        FOR v_day IN
            SELECT v_tomorrow
            UNION
            SELECT v.effective_from
            FROM api.billing_price_versions v
            WHERE v.workspace = v_meta.workspace AND v.endpoint_type = v_type
              AND v.endpoint_name = v_meta.name AND v.model = v_target.model
              AND v.effective_from > v_tomorrow
            ORDER BY 1
        LOOP
            SELECT v.enabled INTO v_enabled
            FROM api.billing_price_versions v
            WHERE v.workspace = v_meta.workspace AND v.endpoint_type = v_type
              AND v.endpoint_name = v_meta.name AND v.model = v_target.model
              AND v.effective_from <= v_day
            ORDER BY v.effective_from DESC, v.version DESC
            LIMIT 1;

            IF FOUND AND v_enabled THEN
                PERFORM api.billing_append_version(
                    v_meta.workspace, v_type, v_meta.name, v_target.model, NULL, NULL,
                    NULL, NULL, NULL, NULL, v_day, FALSE, NULL);
            END IF;
        END LOOP;
    END LOOP;

    RETURN NULL;
END;
$$;
