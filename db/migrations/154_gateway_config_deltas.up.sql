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
