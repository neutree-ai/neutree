CREATE SCHEMA IF NOT EXISTS neutree_gateway;

CREATE TABLE neutree_gateway.config_deltas (
    rev BIGSERIAL PRIMARY KEY,
    resource TEXT NOT NULL,
    op TEXT NOT NULL,
    key TEXT NOT NULL,
    payload JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX config_deltas_latest_idx ON neutree_gateway.config_deltas (resource, key, rev DESC);

GRANT USAGE ON SCHEMA neutree_gateway TO service_role;
GRANT SELECT, INSERT ON neutree_gateway.config_deltas TO service_role;
GRANT USAGE ON SEQUENCE neutree_gateway.config_deltas_rev_seq TO service_role;
GRANT USAGE ON SCHEMA neutree_gateway TO kong_admin;
GRANT SELECT ON neutree_gateway.config_deltas TO kong_admin;

CREATE FUNCTION api.append_gateway_config_deltas(p_deltas JSONB)
RETURNS BIGINT
LANGUAGE plpgsql
AS $$
DECLARE
    v_item RECORD;
    v_inserted BIGINT;
    v_last_rev BIGINT := 0;
BEGIN
    IF p_deltas IS NULL OR jsonb_typeof(p_deltas) <> 'array' THEN
        RAISE EXCEPTION 'p_deltas must be a JSON array';
    END IF;

    IF jsonb_array_length(p_deltas) = 0 THEN
        RETURN 0;
    END IF;

    PERFORM pg_advisory_xact_lock(hashtext('neutree_icp_delta'));

    FOR v_item IN
        SELECT x.resource,
               x.key,
               x.op,
               CASE
                   WHEN x.payload IS NULL OR jsonb_typeof(x.payload) = 'null' THEN NULL
                   ELSE x.payload
               END AS payload
        FROM jsonb_array_elements(p_deltas) WITH ORDINALITY AS y(item, item_order)
        CROSS JOIN LATERAL jsonb_to_record(y.item) AS x(resource TEXT, key TEXT, op TEXT, payload JSONB)
        ORDER BY y.item_order
    LOOP
        v_inserted := NULL;

        WITH latest AS (
            SELECT op, payload
            FROM neutree_gateway.config_deltas
            WHERE resource = v_item.resource AND key = v_item.key
            ORDER BY rev DESC
            LIMIT 1
        ), ins AS (
            INSERT INTO neutree_gateway.config_deltas (resource, key, op, payload)
            SELECT v_item.resource, v_item.key, v_item.op, v_item.payload
            WHERE NOT EXISTS (
                SELECT 1 FROM latest
                WHERE op = v_item.op
                  AND payload IS NOT DISTINCT FROM v_item.payload
            )
            RETURNING rev
        )
        SELECT rev INTO v_inserted FROM ins;

        IF v_inserted IS NOT NULL THEN
            PERFORM pg_notify('neutree_icp_delta', v_inserted::text);
            v_last_rev := v_inserted;
        END IF;
    END LOOP;

    RETURN v_last_rev;
END;
$$;

REVOKE ALL ON FUNCTION api.append_gateway_config_deltas(JSONB) FROM PUBLIC, anonymous, api_user;
GRANT EXECUTE ON FUNCTION api.append_gateway_config_deltas(JSONB) TO service_role;
