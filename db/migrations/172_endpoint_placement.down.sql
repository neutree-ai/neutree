DO $$
BEGIN
    LOCK TABLE api.endpoints IN ACCESS EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM api.endpoints WHERE (spec).placement IS NOT NULL) THEN
        RAISE EXCEPTION 'Cannot remove endpoint placement while placement constraints exist';
    END IF;
    ALTER TYPE api.endpoint_spec DROP ATTRIBUTE placement;
END;
$$;
