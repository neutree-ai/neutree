-- Alerts: what the neutree-core rules report, the AlertReceivers that get
-- notified, and the outbox that delivers the notifications. An alert is a
-- fact pushed by a sender, so it is a plain table; an AlertReceiver is user
-- intent, so it is a Kind.
--
-- An alert is firing while its sender keeps refreshing it. When the refresh
-- stops (ends_at passes), it becomes stale: the sender is gone and the state
-- is unknown, so it is not reported as resolved. Only an explicit resolve
-- closes it.

SELECT api.update_admin_permissions();

-- ----------------------
-- Resource: AlertReceiver (v1)
-- ----------------------
-- Global, like LogSink: metadata.workspace is always NULL, and access is by
-- the alert_receiver:* permissions with a NULL workspace. A receiver limits
-- itself to a workspace with spec.match_labels.workspace. Type-specific
-- settings live in a JSONB field named after the type. spec.locale is the
-- language of the notification text; neutree-api checks it against the
-- locales it has, so this only checks the tag's form.

CREATE TYPE api.alert_receiver_spec AS (
    type TEXT,
    enabled BOOLEAN,
    webhook JSONB,
    match_labels JSONB,
    locale TEXT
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

CREATE UNIQUE INDEX alert_receivers_name_unique_idx ON api.alert_receivers (((metadata).name));

-- spec.webhook.secret is write-only, like the identity source secrets:
-- validate_alert_receiver_spec encrypts it here keyed by app.settings.jwt_secret
-- and drops it from spec; a write without one keeps the stored secret. Only
-- claim_alert_notifications decrypts it.
CREATE TABLE api.alert_receiver_secrets (
    receiver_id INTEGER PRIMARY KEY,
    webhook_secret BYTEA
);

REVOKE ALL ON api.alert_receiver_secrets FROM PUBLIC, api_user, anonymous, service_role;

ALTER TABLE api.alert_receiver_secrets ENABLE ROW LEVEL SECURITY;

-- Normalizes the row: no workspace, enabled defaults to true, and spec.webhook
-- holds only the settings neutree-core reads, each with the type it decodes.
CREATE OR REPLACE FUNCTION api.validate_alert_receiver_spec()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    hook JSONB;
    timeout JSONB;
    meta api.metadata;
    spec api.alert_receiver_spec;
    v_host TEXT;
    v_ip INET;
    v_secret TEXT;
    v_key TEXT;
BEGIN
    -- The secret below is written before the insert can conflict, so an insert
    -- with ON CONFLICT DO NOTHING would replace another receiver's secret.
    IF TG_OP = 'INSERT' AND EXISTS (SELECT 1 FROM api.alert_receivers r WHERE r.id = NEW.id) THEN
        RAISE unique_violation USING
            MESSAGE = format('alert receiver %s already exists', NEW.id),
            HINT = 'Leave id out to create a receiver; update an existing one with PATCH';
    END IF;

    meta := NEW.metadata;
    spec := NEW.spec;

    IF COALESCE(meta.workspace, '') <> '' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10360","message": "An alert receiver is global and has no workspace","hint": "Remove metadata.workspace; set spec.match_labels.workspace to receive the alerts of one workspace"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    meta.workspace := NULL;
    NEW.metadata := meta;

    IF spec.type IS DISTINCT FROM 'webhook' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10339","message": "spec.type is invalid","hint": "Supported alert receiver types: webhook"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    hook := spec.webhook;

    IF hook IS NULL OR jsonb_typeof(hook) <> 'object'
       OR jsonb_typeof(hook->'url') IS DISTINCT FROM 'string' OR trim(hook->>'url') = '' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10374","message": "spec.webhook.url is required","hint": "Provide the URL the alerts are posted to, e.g. https://hooks.example.com/alerts"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF NOT (hook->>'url' ~* '^https?://[^/?#]+') THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10375","message": "spec.webhook.url must be an http:// or https:// URL"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    -- An early answer for hosts that can never be a receiver. neutree-core
    -- checks every resolved address when it connects, which is the real guard.
    v_host := lower(substring(hook->>'url' from '^[A-Za-z]+://(?:[^/?#@]*@)?(\[[^]/?#]*\]|[^/?#:]*)'));
    v_host := btrim(rtrim(v_host, '.'), '[]');

    BEGIN
        v_ip := v_host::inet;
    EXCEPTION WHEN others THEN
        v_ip := NULL;
    END;

    IF family(v_ip) = 6 AND v_ip << '::ffff:0.0.0.0/96'::inet THEN
        v_ip := '0.0.0.0'::inet + (v_ip - '::ffff:0.0.0.0'::inet);
    END IF;

    IF v_host = 'localhost' OR v_host LIKE '%.localhost'
       OR v_ip << ANY (ARRAY['127.0.0.0/8', '169.254.0.0/16', '224.0.0.0/4', 'fe80::/10', 'ff00::/8']::inet[])
       OR v_ip = ANY (ARRAY['0.0.0.0', '::', '::1']::inet[]) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10363","message": "spec.webhook.url must not point at a loopback, link-local, unspecified or multicast address","hint": "Use an address the receiver is reachable at from neutree-core"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    timeout := hook->'timeout_seconds';

    IF timeout IS NOT NULL AND jsonb_typeof(timeout) <> 'null'
       AND (jsonb_typeof(timeout) <> 'number' OR (timeout #>> '{}')::numeric NOT BETWEEN 1 AND 60
            OR (timeout #>> '{}')::numeric <> trunc((timeout #>> '{}')::numeric)) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10376","message": "spec.webhook.timeout_seconds must be an integer from 1 to 60"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    -- Standard Webhooks secret format; empty means unsigned.
    IF hook ? 'secret' AND jsonb_typeof(hook->'secret') <> 'null'
       AND (jsonb_typeof(hook->'secret') <> 'string'
            OR (hook->>'secret' <> ''
                AND hook->>'secret' !~ '^whsec_([A-Za-z0-9+/]{4})*([A-Za-z0-9+/]{4}|[A-Za-z0-9+/]{3}=|[A-Za-z0-9+/]{2}==)$')) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10377","message": "spec.webhook.secret must be whsec_ followed by a base64-encoded key","hint": "Leave it empty to send unsigned requests"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    -- neutree-api parses the certificates; this only rejects what cannot be PEM.
    IF hook ? 'ca_cert' AND jsonb_typeof(hook->'ca_cert') <> 'null'
       AND (jsonb_typeof(hook->'ca_cert') <> 'string'
            OR (btrim(hook->>'ca_cert') <> '' AND position('-----BEGIN CERTIFICATE-----' IN hook->>'ca_cert') = 0)) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10365","message": "spec.webhook.ca_cert must hold PEM certificates","hint": "Paste the CA certificate(s) in PEM form"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF hook ? 'insecure_skip_verify' AND jsonb_typeof(hook->'insecure_skip_verify') NOT IN ('boolean', 'null') THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10366","message": "spec.webhook.insecure_skip_verify must be true or false"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF spec.match_labels IS NOT NULL AND jsonb_typeof(spec.match_labels) <> 'null'
       AND (jsonb_typeof(spec.match_labels) <> 'object'
            OR EXISTS (SELECT 1 FROM jsonb_each(spec.match_labels) e WHERE jsonb_typeof(e.value) <> 'string')) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10378","message": "spec.match_labels must map label names to string values"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF COALESCE(spec.locale, '') !~ '^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10368","message": "spec.locale must be a BCP 47 language tag","hint": "e.g. en-US"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    spec.enabled := COALESCE(spec.enabled, true);
    IF jsonb_typeof(spec.match_labels) = 'null' THEN
        spec.match_labels := NULL;
    END IF;

    v_secret := NULLIF(hook->>'secret', '');
    -- Other keys would reach neutree-core too, whose JSON decoding matches
    -- keys case-insensitively, so they are dropped rather than kept.
    spec.webhook := jsonb_strip_nulls(jsonb_build_object(
        'url', hook->'url',
        'timeout_seconds', CASE WHEN jsonb_typeof(timeout) = 'number' THEN to_jsonb((timeout #>> '{}')::numeric::integer) END,
        'ca_cert', hook->'ca_cert',
        'insecure_skip_verify', hook->'insecure_skip_verify'
    ));
    NEW.spec := spec;

    IF v_secret IS NOT NULL THEN
        v_key := current_setting('app.settings.jwt_secret', true);

        IF COALESCE(v_key, '') = '' THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10364","message": "The webhook secret cannot be encrypted","hint": "app.settings.jwt_secret is not set for this database session"}',
                detail = '{"status": 500, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        INSERT INTO api.alert_receiver_secrets AS s (receiver_id, webhook_secret)
        VALUES (NEW.id, pgp_sym_encrypt(v_secret, v_key, 'cipher-algo=aes256'))
        ON CONFLICT (receiver_id) DO UPDATE SET webhook_secret = EXCLUDED.webhook_secret;
    END IF;

    RETURN NEW;
END;
$$;

-- No foreign key: the BEFORE INSERT trigger writes the secret before the
-- receiver row exists.
CREATE OR REPLACE FUNCTION api.alert_receivers_after_delete()
RETURNS TRIGGER
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    DELETE FROM api.alert_receiver_secrets WHERE receiver_id = OLD.id;
    RETURN OLD;
END;
$$;

CREATE TRIGGER alert_receivers_after_delete
    AFTER DELETE ON api.alert_receivers
    FOR EACH ROW
    EXECUTE FUNCTION api.alert_receivers_after_delete();

REVOKE ALL ON FUNCTION api.validate_alert_receiver_spec() FROM PUBLIC;
REVOKE ALL ON FUNCTION api.alert_receivers_after_delete() FROM PUBLIC;

CREATE TRIGGER validate_alert_receiver_spec_on_alert_receivers
    BEFORE INSERT OR UPDATE ON api.alert_receivers
    FOR EACH ROW
    EXECUTE FUNCTION api.validate_alert_receiver_spec();

ALTER TABLE api.alert_receivers ENABLE ROW LEVEL SECURITY;

-- Global resource, so the workspace argument is NULL.
CREATE POLICY "alert_receiver read policy" ON api.alert_receivers
    FOR SELECT
    USING (
        api.has_permission(auth.uid(), 'alert_receiver:read', NULL)
    );

CREATE POLICY "alert_receiver create policy" ON api.alert_receivers
    FOR INSERT
    WITH CHECK (
        api.has_permission(auth.uid(), 'alert_receiver:create', NULL)
    );

CREATE POLICY "alert_receiver update policy" ON api.alert_receivers
    FOR UPDATE
    USING (true)
    WITH CHECK (
        (
            api.has_permission(auth.uid(), 'alert_receiver:update', NULL)
            AND (metadata).deletion_timestamp IS NULL
        )
        OR
        (
            api.has_permission(auth.uid(), 'alert_receiver:delete', NULL)
            AND (metadata).deletion_timestamp IS NOT NULL
        )
    );

CREATE POLICY "alert_receiver delete policy" ON api.alert_receivers
    FOR DELETE
    USING (
        api.has_permission(auth.uid(), 'alert_receiver:delete', NULL)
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
    -- when it was resolved.
    ends_at TIMESTAMPTZ NOT NULL,
    last_received_at TIMESTAMPTZ NOT NULL,
    stale_at TIMESTAMPTZ,
    resolved_at TIMESTAMPTZ,
    generator_url TEXT NOT NULL DEFAULT '',
    -- 'core:<rule>' for a neutree-core rule.
    source TEXT NOT NULL
);

COMMENT ON TABLE api.alerts IS
    'Read-only over REST. Written only by api.ingest_alerts and api.mark_stale_alerts, which keep one active (firing or stale) row per fingerprint and enqueue notifications in the same transaction.';

-- One active row per fingerprint; a resolved alert that fires again gets a new row.
CREATE UNIQUE INDEX alerts_active_fingerprint_idx ON api.alerts (fingerprint) WHERE state IN ('firing', 'stale');
CREATE INDEX alerts_workspace_state_starts_at_idx ON api.alerts (workspace, state, starts_at DESC);
-- Lists across workspaces, and the open alerts of an endpoint: a filter on
-- labels is not leakproof, so under RLS an index on it would not be used.
CREATE INDEX alerts_state_starts_at_idx ON api.alerts (state, starts_at DESC);
CREATE INDEX alerts_firing_ends_at_idx ON api.alerts (ends_at) WHERE state = 'firing';
CREATE INDEX alerts_resolved_at_idx ON api.alerts (resolved_at) WHERE state = 'resolved';

ALTER TABLE api.alerts ENABLE ROW LEVEL SECURITY;

-- The workspaces with alerts whose alerts the caller may read. It steps
-- through the index from one workspace to the next, so the policy below checks
-- the permission once per workspace, not once per row.
CREATE OR REPLACE FUNCTION api.readable_alert_workspaces()
RETURNS SETOF TEXT
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
    WITH RECURSIVE ws AS (
        SELECT min(a.workspace) AS name FROM api.alerts a
        UNION ALL
        SELECT (SELECT min(a.workspace) FROM api.alerts a WHERE a.workspace > ws.name)
        FROM ws
        WHERE ws.name IS NOT NULL
    )
    SELECT ws.name
    FROM ws
    WHERE ws.name IS NOT NULL
      AND api.has_permission(auth.uid(), 'alert:read', ws.name);
$$;

REVOKE ALL ON FUNCTION api.readable_alert_workspaces() FROM PUBLIC, anonymous;
GRANT EXECUTE ON FUNCTION api.readable_alert_workspaces() TO api_user;

-- The NULL check decides only for global alerts: it can hold for a caller who
-- may read a single workspace, so it must not open the others.
CREATE POLICY "alert read policy" ON api.alerts
    FOR SELECT
    USING (
        CASE
            WHEN workspace IS NULL THEN (SELECT api.has_permission(auth.uid(), 'alert:read', NULL))
            ELSE workspace IN (SELECT api.readable_alert_workspaces())
        END
    );

REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON api.alerts FROM api_user;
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
    -- The alert's; a receiver gets the events of one fingerprint in order.
    fingerprint TEXT NOT NULL,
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
CREATE INDEX alert_notifications_pending_order_idx ON api.alert_notifications (receiver_id, fingerprint, id) WHERE status = 'pending';

ALTER TABLE api.alert_notifications ENABLE ROW LEVEL SECURITY;
REVOKE ALL ON api.alert_notifications FROM api_user, anonymous;

-- ----------------------
-- RPCs
-- ----------------------

-- Adds one notification of p_event for every enabled receiver whose
-- match_labels are all present in the alert's labels.
CREATE OR REPLACE FUNCTION api.enqueue_alert_notifications(p_alert api.alerts, p_event TEXT)
RETURNS INTEGER
LANGUAGE sql
SET search_path = pg_catalog
AS $$
    WITH ins AS (
        INSERT INTO api.alert_notifications (alert_id, receiver_id, event, fingerprint, payload)
        SELECT p_alert.id, r.id, p_event, p_alert.fingerprint, jsonb_build_object(
            'fingerprint', p_alert.fingerprint,
            'state', p_alert.state,
            'labels', p_alert.labels,
            'annotations', p_alert.annotations,
            'starts_at', p_alert.starts_at,
            'ends_at', p_alert.ends_at,
            'stale_at', p_alert.stale_at,
            'resolved_at', p_alert.resolved_at,
            'generator_url', p_alert.generator_url,
            'source', p_alert.source
        )
        FROM api.alert_receivers r
        WHERE (r.metadata).deletion_timestamp IS NULL
          AND (r.spec).enabled IS TRUE
          AND p_alert.labels @> COALESCE((r.spec).match_labels, '{}'::jsonb)
        RETURNING 1
    )
    SELECT count(*)::integer FROM ins;
$$;

-- Records a batch of alerts. p_alerts is an array of {fingerprint, labels,
-- annotations, generator_url, resolved}. Every time is this database's, so a
-- sender's clock never decides whether an alert fires or resolves. Without
-- resolved, the alert fires (new, or a refresh of the active one) until now +
-- 5 minutes; a refresh that brings a stale alert back to firing notifies
-- 'firing' again, so receivers learn the sender is back and the alert is still
-- open. resolved: true resolves the active alert, if any, and is a no-op
-- otherwise. p_source is stored as the alerts' source. Only neutree-core
-- (service_role) calls it; there is no external write API.
CREATE OR REPLACE FUNCTION api.ingest_alerts(p_alerts JSONB, p_source TEXT)
RETURNS JSONB
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
DECLARE
    v_now TIMESTAMPTZ := now();
    v_item JSONB;
    v_labels JSONB;
    v_annotations JSONB;
    v_workspace TEXT;
    v_upsert RECORD;
    v_was_stale BOOLEAN;
    v_row api.alerts;
    v_created INTEGER := 0;
    v_refreshed INTEGER := 0;
    v_resolved INTEGER := 0;
    v_ignored INTEGER := 0;
BEGIN
    -- Validate everything before the first write.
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
                USING message = '{"code": "10361","message": "annotations must map names to string values"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

        IF jsonb_typeof(v_item->'fingerprint') IS DISTINCT FROM 'string'
           OR NOT (v_item->>'fingerprint' ~ '^[0-9a-f]{16}$') THEN
            RAISE sqlstate 'PGRST'
                USING message = '{"code": "10349","message": "fingerprint must be 16 lowercase hex digits"}',
                detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
        END IF;

    END LOOP;

    FOR v_item IN SELECT value FROM jsonb_array_elements(p_alerts) LOOP
        v_labels := v_item->'labels';
        v_annotations := COALESCE(NULLIF(v_item->'annotations', 'null'::jsonb), '{}'::jsonb);
        v_workspace := NULLIF(v_labels->>'workspace', '');

        IF NOT COALESCE((v_item->>'resolved')::boolean, false) THEN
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
                v_now, v_now + interval '5 minutes', v_now, COALESCE(v_item->>'generator_url', ''), p_source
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
                ends_at = v_now,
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
-- a claimed row is due again only if its result is never recorded. Only the
-- oldest pending row of a (receiver, fingerprint) is taken, so a receiver
-- never gets an event before an earlier one of the same alert, even one in
-- backoff or leased; the next goes once it is delivered or dead. A receiver
-- gets no more rows than p_receiver_limit minus what p_busy (receiver id ->
-- deliveries in flight in the caller) says it already holds.
--
-- Due rows are made dead instead of being returned when their receiver is
-- deleted or disabled, when they were claimed p_max_attempts times (which
-- bounds the attempts even when recording a result keeps failing), or when
-- they are over an hour old and a later event of the same alert waits for the
-- same receiver. The last bounds the backlog of a receiver that was down: the
-- newest event, the alert's current state, always stays.
--
-- Returns {"notifications": [...], "dead": [{receiver_name, reason, count}]}:
-- the claimed rows, and what this call made dead, for neutree-core to log. A
-- claimed row whose webhook secret does not decrypt has no webhook and an
-- error instead, and counts as a failed attempt.
CREATE OR REPLACE FUNCTION api.claim_alert_notifications(
    p_limit INTEGER DEFAULT 32,
    p_lease_seconds INTEGER DEFAULT 300,
    p_max_attempts INTEGER DEFAULT 12,
    p_receiver_limit INTEGER DEFAULT 4,
    p_busy JSONB DEFAULT '{}'::jsonb
)
RETURNS JSONB
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    v_key TEXT := current_setting('app.settings.jwt_secret', true);
    v_ids BIGINT[];
    v_receiver RECORD;
    v_hooks JSONB := '{}'::jsonb;
    v_errors JSONB := '{}'::jsonb;
    v_dead JSONB;
    v_rows JSONB;
BEGIN
    IF COALESCE(v_key, '') = '' THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10364","message": "Webhook secrets cannot be decrypted","hint": "app.settings.jwt_secret is not set for this database session"}',
            detail = '{"status": 500, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    WITH doomed AS (
        SELECT n.id,
               CASE
                   WHEN r.id IS NULL THEN 'receiver was deleted or disabled'
                   WHEN n.attempts >= p_max_attempts
                       THEN format('gave up after %s attempts; the result of the last one was not recorded', n.attempts)
                   ELSE 'superseded by a later event of the same alert'
               END AS reason
        FROM api.alert_notifications n
        LEFT JOIN api.alert_receivers r
            ON r.id = n.receiver_id
           AND (r.metadata).deletion_timestamp IS NULL
           AND (r.spec).enabled IS TRUE
        WHERE n.status = 'pending'
          AND n.next_attempt_at <= now()
          AND (r.id IS NULL
               OR n.attempts >= p_max_attempts
               OR (n.created_at < now() - interval '1 hour'
                   AND EXISTS (
                       SELECT 1 FROM api.alert_notifications o
                       WHERE o.status = 'pending'
                         AND o.receiver_id = n.receiver_id
                         AND o.fingerprint = n.fingerprint
                         AND o.id > n.id
                   )))
    ), dead AS (
        UPDATE api.alert_notifications n
        SET status = 'dead', last_error = d.reason
        FROM doomed d
        WHERE n.id = d.id
        RETURNING n.receiver_id, n.last_error
    )
    SELECT COALESCE(jsonb_agg(jsonb_build_object(
               'receiver_name', (r.metadata).name, 'reason', g.last_error, 'count', g.count)), '[]'::jsonb)
    INTO v_dead
    FROM (SELECT d.receiver_id, d.last_error, count(*) AS count FROM dead d GROUP BY d.receiver_id, d.last_error) g
    LEFT JOIN api.alert_receivers r ON r.id = g.receiver_id;

    WITH heads AS (
        SELECT n.id, n.receiver_id, n.next_attempt_at,
               row_number() OVER (PARTITION BY n.receiver_id ORDER BY n.next_attempt_at, n.id) AS nth
        FROM api.alert_notifications n
        WHERE n.status = 'pending' AND n.next_attempt_at <= now()
          AND NOT EXISTS (
              SELECT 1 FROM api.alert_notifications o
              WHERE o.status = 'pending'
                AND o.receiver_id = n.receiver_id
                AND o.fingerprint = n.fingerprint
                AND o.id < n.id
          )
    ), picked AS (
        SELECT h.id
        FROM heads h
        WHERE h.nth <= p_receiver_limit - COALESCE((p_busy ->> h.receiver_id::text)::integer, 0)
        ORDER BY h.next_attempt_at, h.id
        LIMIT p_limit
    ), due AS (
        -- Row locks are not allowed with the window above, so they are taken here.
        SELECT n.id
        FROM api.alert_notifications n
        WHERE n.id IN (SELECT p.id FROM picked p) AND n.status = 'pending' AND n.next_attempt_at <= now()
        FOR UPDATE SKIP LOCKED
    ), claimed AS (
        UPDATE api.alert_notifications n
        SET attempts = n.attempts + 1,
            next_attempt_at = now() + make_interval(secs => p_lease_seconds)
        FROM due
        WHERE n.id = due.id
        RETURNING n.id
    )
    SELECT COALESCE(array_agg(c.id), '{}') INTO v_ids FROM claimed c;

    -- Decrypt once per receiver. A secret that does not decrypt, as after the
    -- key changed, fails only its own receiver's notifications, and only until
    -- the secret is set again.
    FOR v_receiver IN
        SELECT r.id, (r.spec).webhook AS hook, s.webhook_secret
        FROM api.alert_receivers r
        LEFT JOIN api.alert_receiver_secrets s ON s.receiver_id = r.id
        WHERE r.id IN (SELECT n.receiver_id FROM api.alert_notifications n WHERE n.id = ANY (v_ids))
    LOOP
        BEGIN
            v_hooks := v_hooks || jsonb_build_object(v_receiver.id::text,
                CASE WHEN v_receiver.webhook_secret IS NULL THEN v_receiver.hook
                     ELSE v_receiver.hook || jsonb_build_object('secret', pgp_sym_decrypt(v_receiver.webhook_secret, v_key))
                END);
        EXCEPTION WHEN others THEN
            v_errors := v_errors || jsonb_build_object(v_receiver.id::text,
                'the webhook secret cannot be decrypted; set the receiver''s secret again');
        END;
    END LOOP;

    SELECT COALESCE(jsonb_agg(jsonb_build_object(
               'id', n.id,
               'alert_id', n.alert_id,
               'event', n.event,
               'payload', n.payload,
               'attempts', n.attempts,
               'receiver_id', n.receiver_id,
               'receiver_name', (r.metadata).name,
               'locale', (r.spec).locale,
               'webhook', v_hooks -> n.receiver_id::text,
               'error', v_errors ->> n.receiver_id::text
           ) ORDER BY n.id), '[]'::jsonb)
    INTO v_rows
    FROM api.alert_notifications n
    JOIN api.alert_receivers r ON r.id = n.receiver_id
    WHERE n.id = ANY (v_ids);

    RETURN jsonb_build_object('notifications', v_rows, 'dead', v_dead);
END;
$$;

-- Records the result of a delivery attempt of a claimed notification.
-- p_status: 'delivered'; 'dead' (give up); 'pending' (retry
-- p_retry_after_seconds from now, by this database's clock); 'released' (the
-- attempt was cut short, as on shutdown: due again now, and not counted).
-- Returns false when the notification is no longer pending.
CREATE OR REPLACE FUNCTION api.complete_alert_notification(
    p_id BIGINT,
    p_status TEXT,
    p_error TEXT DEFAULT NULL,
    p_retry_after_seconds INTEGER DEFAULT NULL
)
RETURNS BOOLEAN
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog
AS $$
BEGIN
    IF p_status IS NULL OR p_status NOT IN ('delivered', 'dead', 'pending', 'released') THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10362","message": "status must be delivered, dead, pending or released"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    IF p_status = 'pending' AND (p_retry_after_seconds IS NULL OR p_retry_after_seconds < 0) THEN
        RAISE sqlstate 'PGRST'
            USING message = '{"code": "10362","message": "a retry needs retry_after_seconds of 0 or more"}',
            detail = '{"status": 400, "headers": {"X-Powered-By": "Neutree"}}';
    END IF;

    UPDATE api.alert_notifications
    SET status = CASE WHEN p_status = 'released' THEN 'pending' ELSE p_status END,
        last_error = CASE p_status WHEN 'delivered' THEN NULL WHEN 'released' THEN last_error ELSE p_error END,
        delivered_at = CASE WHEN p_status = 'delivered' THEN now() ELSE NULL END,
        attempts = CASE WHEN p_status = 'released' THEN greatest(attempts - 1, 0) ELSE attempts END,
        next_attempt_at = CASE p_status
            WHEN 'pending' THEN now() + make_interval(secs => p_retry_after_seconds)
            WHEN 'released' THEN now()
            ELSE next_attempt_at
        END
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
REVOKE ALL ON FUNCTION api.ingest_alerts(JSONB, TEXT) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.enqueue_alert_notifications(api.alerts, TEXT) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.mark_stale_alerts(INTEGER) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.claim_alert_notifications(INTEGER, INTEGER, INTEGER, INTEGER, JSONB) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.complete_alert_notification(BIGINT, TEXT, TEXT, INTEGER) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.cleanup_resolved_alerts(INTERVAL, INTEGER) FROM PUBLIC, anonymous, api_user;
REVOKE ALL ON FUNCTION api.cleanup_alert_notifications(INTERVAL, INTEGER) FROM PUBLIC, anonymous, api_user;
GRANT EXECUTE ON FUNCTION api.ingest_alerts(JSONB, TEXT) TO service_role;
GRANT EXECUTE ON FUNCTION api.mark_stale_alerts(INTEGER) TO service_role;
GRANT EXECUTE ON FUNCTION api.claim_alert_notifications(INTEGER, INTEGER, INTEGER, INTEGER, JSONB) TO service_role;
GRANT EXECUTE ON FUNCTION api.complete_alert_notification(BIGINT, TEXT, TEXT, INTEGER) TO service_role;
GRANT EXECUTE ON FUNCTION api.cleanup_resolved_alerts(INTERVAL, INTEGER) TO service_role;
GRANT EXECUTE ON FUNCTION api.cleanup_alert_notifications(INTERVAL, INTEGER) TO service_role;
