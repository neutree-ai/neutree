-- Alerts: what an Alertmanager-compatible sender (vmalert) or a neutree-core
-- rule reports, the AlertReceivers that get notified, and the outbox that
-- delivers the notifications. An alert is a fact pushed from outside, so it is
-- a plain table; an AlertReceiver is user intent, so it is a Kind.
--
-- An alert is firing while its sender keeps refreshing it. When the refresh
-- stops (ends_at passes), it becomes stale: the sender is gone and the state
-- is unknown, so it is not reported as resolved. Only an explicit resolve
-- closes it.

SELECT api.update_admin_permissions();

-- ----------------------
-- Resource: AlertReceiver (v1)
-- ----------------------
-- Type-specific settings live in a JSONB field named after the type, as in
-- LogSink. A receiver without a workspace is global: it receives the alerts
-- of every workspace and the global ones.

CREATE TYPE api.alert_receiver_spec AS (
    type TEXT,
    enabled BOOLEAN,
    webhook JSONB,
    match_labels JSONB
);

CREATE TYPE api.alert_receiver_status AS (
    phase TEXT,
    last_transition_time TIMESTAMPTZ,
    error_message TEXT
);

CREATE TABLE api.alert_receivers (
    id SERIAL PRIMARY KEY,
    api_version TEXT NOT NULL,
    kind TEXT NOT NULL,
    metadata api.metadata,
    spec api.alert_receiver_spec,
    status api.alert_receiver_status
);

CREATE TRIGGER update_alert_receivers_update_timestamp
    BEFORE UPDATE ON api.alert_receivers
    FOR EACH ROW
    EXECUTE FUNCTION update_metadata_update_timestamp_column();

CREATE TRIGGER set_alert_receivers_default_timestamp
    BEFORE INSERT ON api.alert_receivers
    FOR EACH ROW
    EXECUTE FUNCTION set_default_metadata_timestamp_column();

CREATE TRIGGER validate_name_on_alert_receivers
    BEFORE INSERT OR UPDATE ON api.alert_receivers
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_metadata_name();

-- COALESCE: global receivers (NULL workspace) must have unique names too.
CREATE UNIQUE INDEX alert_receivers_name_workspace_unique_idx
    ON api.alert_receivers ((COALESCE((metadata).workspace, '')), ((metadata).name));

-- Runs on UPDATE as well: the API backfills the masked secret before a PATCH
-- reaches the database. Normalizes an empty workspace to NULL (global) and an
-- unset enabled to true.
CREATE OR REPLACE FUNCTION api.validate_alert_receiver_spec()
RETURNS TRIGGER AS $$
DECLARE
    hook JSONB;
    timeout JSONB;
    meta api.metadata;
    spec api.alert_receiver_spec;
BEGIN
    meta := NEW.metadata;
    meta.workspace := NULLIF(meta.workspace, '');
    NEW.metadata := meta;

    IF (NEW.spec).type IS DISTINCT FROM 'webhook' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10339","message": "spec.type is invalid","hint": "Supported alert receiver types: webhook"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    hook := (NEW.spec).webhook;

    IF hook IS NULL OR jsonb_typeof(hook) <> 'object'
       OR jsonb_typeof(hook->'url') IS DISTINCT FROM 'string' OR trim(hook->>'url') = '' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10340","message": "spec.webhook.url is required","hint": "Provide the URL the alerts are posted to, e.g. https://hooks.example.com/alerts"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF NOT (hook->>'url' ~* '^https?://[^/?#]+') THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10341","message": "spec.webhook.url must be an http:// or https:// URL"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    timeout := hook->'timeout_seconds';

    IF timeout IS NOT NULL AND jsonb_typeof(timeout) <> 'null'
       AND (jsonb_typeof(timeout) <> 'number' OR (timeout #>> '{}')::numeric NOT BETWEEN 1 AND 60
            OR (timeout #>> '{}')::numeric <> trunc((timeout #>> '{}')::numeric)) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10342","message": "spec.webhook.timeout_seconds must be an integer from 1 to 60"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF hook ? 'secret' AND jsonb_typeof(hook->'secret') NOT IN ('string', 'null') THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10343","message": "spec.webhook.secret must be a string"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF (NEW.spec).match_labels IS NOT NULL AND jsonb_typeof((NEW.spec).match_labels) <> 'null'
       AND (jsonb_typeof((NEW.spec).match_labels) <> 'object'
            OR EXISTS (SELECT 1 FROM jsonb_each((NEW.spec).match_labels) e WHERE jsonb_typeof(e.value) <> 'string')) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10344","message": "spec.match_labels must map label names to string values"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    spec := NEW.spec;
    spec.enabled := COALESCE(spec.enabled, true);
    IF jsonb_typeof(spec.match_labels) = 'null' THEN
        spec.match_labels := NULL;
    END IF;
    NEW.spec := spec;

    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER validate_alert_receiver_spec_on_alert_receivers
    BEFORE INSERT OR UPDATE ON api.alert_receivers
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_alert_receiver_spec();

ALTER TABLE api.alert_receivers ENABLE ROW LEVEL SECURITY;

-- A NULL workspace asks for a global grant, so only admins manage global receivers.
CREATE POLICY "alert_receiver read policy" ON api.alert_receivers
    FOR SELECT
    USING (
        api.has_permission(auth.uid(), 'alert_receiver:read', (metadata).workspace)
    );

CREATE POLICY "alert_receiver create policy" ON api.alert_receivers
    FOR INSERT
    WITH CHECK (
        api.has_permission(auth.uid(), 'alert_receiver:create', (metadata).workspace)
    );

CREATE POLICY "alert_receiver update policy" ON api.alert_receivers
    FOR UPDATE
    USING (true)
    WITH CHECK (
        (
            api.has_permission(auth.uid(), 'alert_receiver:update', (metadata).workspace)
            AND (metadata).deletion_timestamp IS NULL
        )
        OR
        (
            api.has_permission(auth.uid(), 'alert_receiver:delete', (metadata).workspace)
            AND (metadata).deletion_timestamp IS NOT NULL
        )
    );

CREATE POLICY "alert_receiver delete policy" ON api.alert_receivers
    FOR DELETE
    USING (
        api.has_permission(auth.uid(), 'alert_receiver:delete', (metadata).workspace)
    );

CREATE TRIGGER enforce_soft_delete_integrity_alert_receivers
    BEFORE UPDATE ON api.alert_receivers
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_soft_delete();

-- ----------------------
-- Alerts
-- ----------------------
CREATE TABLE api.alerts (
    id BIGSERIAL PRIMARY KEY,
    -- LabelSet.Fingerprint() of prometheus/common, 16 hex digits.
    fingerprint TEXT NOT NULL,
    -- labels.workspace; NULL is a global alert.
    workspace TEXT,
    alertname TEXT NOT NULL,
    labels JSONB NOT NULL,
    annotations JSONB NOT NULL DEFAULT '{}'::jsonb,
    state TEXT NOT NULL CHECK (state IN ('firing', 'stale', 'resolved')),
    starts_at TIMESTAMPTZ NOT NULL,
    -- While firing: when the alert goes stale unless refreshed. Once resolved:
    -- the end the sender reported.
    ends_at TIMESTAMPTZ NOT NULL,
    last_received_at TIMESTAMPTZ NOT NULL,
    stale_at TIMESTAMPTZ,
    resolved_at TIMESTAMPTZ,
    generator_url TEXT NOT NULL DEFAULT '',
    -- 'external' for the ingest API, 'core:<rule>' for a neutree-core rule.
    source TEXT NOT NULL
);

COMMENT ON TABLE api.alerts IS
    'Read-only over REST. Written only by api.ingest_alerts and api.mark_stale_alerts, which keep one active (firing or stale) row per fingerprint and enqueue notifications in the same transaction.';

-- One active row per fingerprint; a resolved alert that fires again gets a new row.
CREATE UNIQUE INDEX alerts_active_fingerprint_idx ON api.alerts (fingerprint) WHERE state IN ('firing', 'stale');
CREATE INDEX alerts_workspace_state_starts_at_idx ON api.alerts (workspace, state, starts_at DESC);
-- Lists across workspaces, and the open alerts of an endpoint, which its page polls.
CREATE INDEX alerts_state_starts_at_idx ON api.alerts (state, starts_at DESC);
CREATE INDEX alerts_active_endpoint_idx ON api.alerts ((labels->>'endpoint')) WHERE state IN ('firing', 'stale');
CREATE INDEX alerts_firing_ends_at_idx ON api.alerts (ends_at) WHERE state = 'firing';
CREATE INDEX alerts_resolved_at_idx ON api.alerts (resolved_at) WHERE state = 'resolved';

ALTER TABLE api.alerts ENABLE ROW LEVEL SECURITY;

CREATE POLICY "alert read policy" ON api.alerts
    FOR SELECT
    USING (
        api.has_permission(auth.uid(), 'alert:read', workspace)
    );

REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON api.alerts FROM api_user, anonymous;
REVOKE ALL ON api.alerts FROM anonymous;

-- ----------------------
-- Outbox
-- ----------------------
-- One row per (alert event, receiver). payload is the alert as it was when
-- the event happened. Only neutree-core (service_role) reads or writes it.
CREATE TABLE api.alert_notifications (
    id BIGSERIAL PRIMARY KEY,
    alert_id BIGINT NOT NULL REFERENCES api.alerts (id) ON DELETE CASCADE,
    -- NULL once the receiver is hard-deleted; such rows are dead.
    receiver_id INTEGER REFERENCES api.alert_receivers (id) ON DELETE SET NULL,
    event TEXT NOT NULL CHECK (event IN ('firing', 'stale', 'resolved')),
    payload JSONB NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivered', 'dead')),
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    delivered_at TIMESTAMPTZ
);

COMMENT ON TABLE api.alert_notifications IS
    'Not exposed to clients. Rows are added by the alert RPCs and claimed and completed by neutree-core through api.claim_alert_notifications and api.complete_alert_notification.';

CREATE INDEX alert_notifications_due_idx ON api.alert_notifications (next_attempt_at, id) WHERE status = 'pending';
CREATE INDEX alert_notifications_finished_idx ON api.alert_notifications (created_at) WHERE status <> 'pending';
CREATE INDEX alert_notifications_alert_id_idx ON api.alert_notifications (alert_id);
CREATE INDEX alert_notifications_receiver_id_idx ON api.alert_notifications (receiver_id);

ALTER TABLE api.alert_notifications ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON api.alert_notifications FROM api_user, anonymous;

-- ----------------------
-- RPCs
-- ----------------------

CREATE OR REPLACE FUNCTION api.alert_is_service_role()
RETURNS BOOLEAN
LANGUAGE sql
STABLE
SET search_path = pg_catalog
AS $$
    SELECT COALESCE((NULLIF(current_setting('request.jwt.claims', true), '')::jsonb ->> 'role') = 'service_role', false)
        OR COALESCE(current_setting('request.jwt.claim.role', true) = 'service_role', false);
$$;

-- Adds one notification of p_event for every enabled receiver that matches the
-- alert: same workspace or global, and every match_labels pair present.
CREATE OR REPLACE FUNCTION api.enqueue_alert_notifications(p_alert api.alerts, p_event TEXT)
RETURNS INTEGER
LANGUAGE sql
SET search_path = pg_catalog
AS $$
    WITH ins AS (
        INSERT INTO api.alert_notifications (alert_id, receiver_id, event, payload)
        SELECT p_alert.id, r.id, p_event, jsonb_build_object(
            'fingerprint', p_alert.fingerprint,
            'state', p_alert.state,
            'labels', p_alert.labels,
            'annotations', p_alert.annotations,
            'starts_at', p_alert.starts_at,
            'ends_at', p_alert.ends_at,
            'stale_at', p_alert.stale_at,
            'resolved_at', p_alert.resolved_at,
            'generator_url', p_alert.generator_url
        )
        FROM api.alert_receivers r
        WHERE (r.metadata).deletion_timestamp IS NULL
          AND (r.spec).enabled IS TRUE
          AND ((r.metadata).workspace IS NULL OR (r.metadata).workspace = p_alert.workspace)
          AND p_alert.labels @> COALESCE((r.spec).match_labels, '{}'::jsonb)
        RETURNING 1
    )
    SELECT count(*)::integer FROM ins;
$$;

-- Records a batch of alerts with Alertmanager's POST /api/v2/alerts semantics.
-- p_alerts is an array of {fingerprint, labels, annotations, starts_at,
-- ends_at, generator_url}. A missing starts_at means now; a missing ends_at
-- means now + 5 minutes. ends_at in the future is a firing alert (new, or a
-- refresh of the active one; a refresh that brings a stale alert back to
-- firing notifies 'firing' again, so receivers learn the sender is back and the
-- alert is still open); ends_at not in the future resolves the active alert, if any.
-- Every alert needs alert:create in the workspace of its labels.workspace
-- (none: a global grant), checked once per workspace; one denial rejects the whole batch. p_source is kept
-- for service_role callers only, every other caller is 'external'.
CREATE OR REPLACE FUNCTION api.ingest_alerts(p_alerts JSONB, p_source TEXT DEFAULT 'external')
RETURNS JSONB
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_service BOOLEAN := api.alert_is_service_role();
    v_source TEXT := 'external';
    v_now TIMESTAMPTZ := now();
    v_item JSONB;
    v_labels JSONB;
    v_annotations JSONB;
    v_workspace TEXT;
    v_starts TIMESTAMPTZ;
    v_ends TIMESTAMPTZ;
    v_upsert RECORD;
    v_was_stale BOOLEAN;
    v_row api.alerts;
    v_created INTEGER := 0;
    v_refreshed INTEGER := 0;
    v_resolved INTEGER := 0;
    v_ignored INTEGER := 0;
BEGIN
    IF v_service AND NULLIF(trim(p_source), '') IS NOT NULL THEN
        v_source := p_source;
    END IF;

    IF jsonb_typeof(p_alerts) IS DISTINCT FROM 'array' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10345","message": "alerts must be a JSON array"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF jsonb_array_length(p_alerts) > 1000 THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10346","message": "too many alerts in one request","hint": "Send at most 1000 alerts per request"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    -- Validate and authorize everything before the first write.
    FOR v_item IN SELECT value FROM jsonb_array_elements(p_alerts) LOOP
        v_labels := v_item->'labels';

        IF jsonb_typeof(v_labels) IS DISTINCT FROM 'object'
           OR jsonb_typeof(v_labels->'alertname') IS DISTINCT FROM 'string'
           OR v_labels->>'alertname' = '' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10347","message": "labels.alertname is required"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        IF EXISTS (SELECT 1 FROM jsonb_each(v_labels) e WHERE jsonb_typeof(e.value) <> 'string') THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10348","message": "label values must be strings"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        IF v_item->'annotations' IS NOT NULL AND jsonb_typeof(v_item->'annotations') <> 'null'
           AND (jsonb_typeof(v_item->'annotations') <> 'object'
                OR EXISTS (SELECT 1 FROM jsonb_each(v_item->'annotations') e WHERE jsonb_typeof(e.value) <> 'string')) THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10352","message": "annotations must map names to string values"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        IF jsonb_typeof(v_item->'fingerprint') IS DISTINCT FROM 'string'
           OR NOT (v_item->>'fingerprint' ~ '^[0-9a-f]{16}$') THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10349","message": "fingerprint must be 16 lowercase hex digits"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

    END LOOP;

    IF NOT v_service AND (auth.uid() IS NULL OR EXISTS (
        SELECT 1
        FROM (SELECT DISTINCT NULLIF(value->'labels'->>'workspace', '') AS workspace FROM jsonb_array_elements(p_alerts)) w
        WHERE api.has_permission(auth.uid(), 'alert:create', w.workspace) IS NOT TRUE
    )) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10350","message": "permission denied: alert:create is required","hint": "Alerts without a workspace label need a global alert:create grant"}',
            detail = '{"status": 403, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    FOR v_item IN SELECT value FROM jsonb_array_elements(p_alerts) LOOP
        v_labels := v_item->'labels';
        v_annotations := COALESCE(NULLIF(v_item->'annotations', 'null'::jsonb), '{}'::jsonb);
        v_workspace := NULLIF(v_labels->>'workspace', '');
        v_starts := COALESCE((v_item->>'starts_at')::timestamptz, v_now);
        v_ends := COALESCE((v_item->>'ends_at')::timestamptz, v_now + interval '5 minutes');

        IF v_ends > v_now THEN
            -- The lock keeps the state read here until the upsert below.
            SELECT state = 'stale' INTO v_was_stale
            FROM api.alerts
            WHERE fingerprint = v_item->>'fingerprint' AND state IN ('firing', 'stale')
            FOR UPDATE;

            INSERT INTO api.alerts AS a (
                fingerprint, workspace, alertname, labels, annotations, state,
                starts_at, ends_at, last_received_at, generator_url, source
            ) VALUES (
                v_item->>'fingerprint', v_workspace, v_labels->>'alertname', v_labels, v_annotations, 'firing',
                LEAST(v_starts, v_now), v_ends, v_now, COALESCE(v_item->>'generator_url', ''), v_source
            )
            ON CONFLICT (fingerprint) WHERE state IN ('firing', 'stale')
            DO UPDATE SET
                state = 'firing',
                stale_at = NULL,
                annotations = EXCLUDED.annotations,
                ends_at = EXCLUDED.ends_at,
                last_received_at = EXCLUDED.last_received_at,
                generator_url = EXCLUDED.generator_url
            RETURNING a AS alert, (a.xmax = 0) AS inserted INTO v_upsert;

            IF v_upsert.inserted OR v_was_stale IS TRUE THEN
                PERFORM api.enqueue_alert_notifications(v_upsert.alert, 'firing');
            END IF;

            IF v_upsert.inserted THEN
                v_created := v_created + 1;
            ELSE
                v_refreshed := v_refreshed + 1;
            END IF;
        ELSE
            UPDATE api.alerts
            SET state = 'resolved',
                ends_at = v_ends,
                resolved_at = v_now,
                last_received_at = v_now,
                annotations = v_annotations
            WHERE fingerprint = v_item->>'fingerprint'
              AND state IN ('firing', 'stale')
            RETURNING * INTO v_row;

            IF FOUND THEN
                PERFORM api.enqueue_alert_notifications(v_row, 'resolved');
                v_resolved := v_resolved + 1;
            ELSE
                v_ignored := v_ignored + 1;
            END IF;
        END IF;
    END LOOP;

    RETURN jsonb_build_object(
        'created', v_created,
        'refreshed', v_refreshed,
        'resolved', v_resolved,
        'ignored', v_ignored
    );
END;
$$;

REVOKE ALL ON FUNCTION api.ingest_alerts(JSONB, TEXT) FROM PUBLIC, anonymous;
GRANT EXECUTE ON FUNCTION api.ingest_alerts(JSONB, TEXT) TO api_user, service_role;

-- Marks firing alerts whose refresh stopped (ends_at passed) as stale and
-- notifies once. Returns how many it marked; callers repeat while it returns p_limit.
CREATE OR REPLACE FUNCTION api.mark_stale_alerts(p_limit INTEGER DEFAULT 1000)
RETURNS INTEGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_row api.alerts;
    v_count INTEGER := 0;
BEGIN
    FOR v_row IN
        UPDATE api.alerts a
        SET state = 'stale', stale_at = now()
        WHERE a.id IN (
            SELECT id FROM api.alerts
            WHERE state = 'firing' AND ends_at <= now()
            ORDER BY ends_at
            LIMIT p_limit
            FOR UPDATE SKIP LOCKED
        )
        RETURNING a.*
    LOOP
        PERFORM api.enqueue_alert_notifications(v_row, 'stale');
        v_count := v_count + 1;
    END LOOP;

    RETURN v_count;
END;
$$;

-- Takes up to p_limit due notifications and leases them for p_lease_seconds:
-- a claimed row is due again only if its result is never recorded. Rows whose
-- receiver is deleted or disabled are made dead instead of being returned.
CREATE OR REPLACE FUNCTION api.claim_alert_notifications(p_limit INTEGER DEFAULT 50, p_lease_seconds INTEGER DEFAULT 60)
RETURNS TABLE (
    id BIGINT,
    alert_id BIGINT,
    event TEXT,
    payload JSONB,
    attempts INTEGER,
    receiver_id INTEGER,
    receiver_name TEXT,
    receiver_workspace TEXT,
    webhook JSONB
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    UPDATE api.alert_notifications n
    SET status = 'dead', last_error = 'receiver was deleted or disabled'
    WHERE n.status = 'pending'
      AND n.next_attempt_at <= now()
      AND NOT EXISTS (
          SELECT 1 FROM api.alert_receivers r
          WHERE r.id = n.receiver_id
            AND (r.metadata).deletion_timestamp IS NULL
            AND (r.spec).enabled IS TRUE
      );

    RETURN QUERY
    WITH due AS (
        SELECT n.id
        FROM api.alert_notifications n
        WHERE n.status = 'pending' AND n.next_attempt_at <= now()
        ORDER BY n.next_attempt_at, n.id
        LIMIT p_limit
        FOR UPDATE SKIP LOCKED
    ), claimed AS (
        UPDATE api.alert_notifications n
        SET attempts = n.attempts + 1,
            next_attempt_at = now() + make_interval(secs => p_lease_seconds)
        FROM due
        WHERE n.id = due.id
        RETURNING n.id, n.alert_id, n.event, n.payload, n.attempts, n.receiver_id
    )
    SELECT c.id, c.alert_id, c.event, c.payload, c.attempts, c.receiver_id,
           (r.metadata).name, (r.metadata).workspace, (r.spec).webhook
    FROM claimed c
    JOIN api.alert_receivers r ON r.id = c.receiver_id
    ORDER BY c.id;
END;
$$;

-- Records the result of a delivery attempt of a claimed notification.
-- p_status: 'delivered'; 'dead' (give up); 'pending' (retry at p_next_attempt_at).
-- Returns false when the notification is no longer pending.
CREATE OR REPLACE FUNCTION api.complete_alert_notification(
    p_id BIGINT,
    p_status TEXT,
    p_error TEXT DEFAULT NULL,
    p_next_attempt_at TIMESTAMPTZ DEFAULT NULL
)
RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    IF p_status NOT IN ('delivered', 'dead', 'pending') THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10351","message": "status must be delivered, dead or pending"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF p_status = 'pending' AND p_next_attempt_at IS NULL THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10351","message": "a retry needs next_attempt_at"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    UPDATE api.alert_notifications
    SET status = p_status,
        last_error = CASE WHEN p_status = 'delivered' THEN NULL ELSE p_error END,
        delivered_at = CASE WHEN p_status = 'delivered' THEN now() ELSE NULL END,
        next_attempt_at = COALESCE(p_next_attempt_at, next_attempt_at)
    WHERE id = p_id AND status = 'pending';

    RETURN FOUND;
END;
$$;

-- Deletes up to p_batch_size resolved alerts resolved before now() - p_older_than,
-- with their notifications. Stale alerts are never deleted here.
CREATE OR REPLACE FUNCTION api.cleanup_resolved_alerts(p_older_than INTERVAL, p_batch_size INTEGER DEFAULT 1000)
RETURNS INTEGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_deleted INTEGER;
BEGIN
    DELETE FROM api.alerts
    WHERE id IN (
        SELECT id FROM api.alerts
        WHERE state = 'resolved' AND resolved_at < now() - p_older_than
        ORDER BY resolved_at
        LIMIT p_batch_size
    );
    GET DIAGNOSTICS v_deleted = ROW_COUNT;

    RETURN v_deleted;
END;
$$;

-- Deletes up to p_batch_size delivered or dead notifications created before
-- now() - p_older_than.
CREATE OR REPLACE FUNCTION api.cleanup_alert_notifications(p_older_than INTERVAL, p_batch_size INTEGER DEFAULT 1000)
RETURNS INTEGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_deleted INTEGER;
BEGIN
    DELETE FROM api.alert_notifications
    WHERE id IN (
        SELECT id FROM api.alert_notifications
        WHERE status <> 'pending' AND created_at < now() - p_older_than
        ORDER BY created_at
        LIMIT p_batch_size
    );
    GET DIAGNOSTICS v_deleted = ROW_COUNT;

    RETURN v_deleted;
END;
$$;

-- neutree-core only.
REVOKE ALL ON FUNCTION api.alert_is_service_role() FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.enqueue_alert_notifications(api.alerts, TEXT) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.mark_stale_alerts(INTEGER) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.claim_alert_notifications(INTEGER, INTEGER) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.complete_alert_notification(BIGINT, TEXT, TEXT, TIMESTAMPTZ) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.cleanup_resolved_alerts(INTERVAL, INTEGER) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.cleanup_alert_notifications(INTERVAL, INTEGER) FROM PUBLIC, anonymous, api_user;
GRANT EXECUTE ON FUNCTION api.mark_stale_alerts(INTEGER) TO service_role;
GRANT EXECUTE ON FUNCTION api.claim_alert_notifications(INTEGER, INTEGER) TO service_role;
GRANT EXECUTE ON FUNCTION api.complete_alert_notification(BIGINT, TEXT, TEXT, TIMESTAMPTZ) TO service_role;
GRANT EXECUTE ON FUNCTION api.cleanup_resolved_alerts(INTERVAL, INTEGER) TO service_role;
GRANT EXECUTE ON FUNCTION api.cleanup_alert_notifications(INTERVAL, INTEGER) TO service_role;
