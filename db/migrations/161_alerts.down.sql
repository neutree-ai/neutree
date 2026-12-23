DROP FUNCTION IF EXISTS api.cleanup_alert_notifications(INTERVAL, INTEGER);
DROP FUNCTION IF EXISTS api.cleanup_resolved_alerts(INTERVAL, INTEGER);
DROP FUNCTION IF EXISTS api.complete_alert_notification(BIGINT, TEXT, TEXT, TIMESTAMPTZ);
DROP FUNCTION IF EXISTS api.claim_alert_notifications(INTEGER, INTEGER, INTEGER, INTEGER, JSONB);
DROP FUNCTION IF EXISTS api.mark_stale_alerts(INTEGER);
DROP FUNCTION IF EXISTS api.ingest_alerts(JSONB, TEXT);
DROP FUNCTION IF EXISTS api.enqueue_alert_notifications(api.alerts, TEXT);

DROP TABLE IF EXISTS api.alert_notifications;
DROP TABLE IF EXISTS api.alerts;
DROP FUNCTION IF EXISTS api.readable_alert_workspaces();

DROP TABLE IF EXISTS api.alert_receivers;
DROP TABLE IF EXISTS api.alert_receiver_secrets;
DROP FUNCTION IF EXISTS api.alert_receivers_after_delete();
DROP FUNCTION IF EXISTS api.validate_alert_receiver_spec();
DROP TYPE IF EXISTS api.alert_receiver_status;
DROP TYPE IF EXISTS api.alert_receiver_spec;

-- The enum values stay (see 160), so take them out of every role, admin included.
UPDATE api.roles
SET spec = ROW(
    (spec).preset_key,
    ARRAY(
        SELECT p FROM unnest((spec).permissions) AS p
        WHERE p::text NOT IN (
            'alert:read',
            'alert_receiver:read', 'alert_receiver:create', 'alert_receiver:update', 'alert_receiver:delete'
        )
    )::api.permission_action[]
)::api.role_spec
WHERE (spec).permissions && ARRAY[
    'alert:read',
    'alert_receiver:read', 'alert_receiver:create', 'alert_receiver:update', 'alert_receiver:delete'
]::api.permission_action[];
