DO $$
BEGIN
    LOCK TABLE api.endpoints IN ACCESS EXCLUSIVE MODE;
    -- Empty selectors carry no constraints, even when clients submit them explicitly.
    IF EXISTS (
        SELECT 1 FROM api.endpoints
        WHERE ((spec).placement -> 'node_selector')::jsonb NOT IN ('null', '{}')
           OR ((spec).placement -> 'device_selector')::jsonb NOT IN ('null', '[]')
    ) THEN
        RAISE EXCEPTION 'Cannot remove endpoint placement while placement constraints exist';
    END IF;
    ALTER TYPE api.endpoint_spec DROP ATTRIBUTE placement;
END;
$$;
