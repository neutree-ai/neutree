package dbtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/neutree-ai/neutree/internal/alert"
)

// These tests cover the alert tables of migration 155: ingest semantics
// (dedupe, refresh, stale, resolve), the notification outbox, RLS on alerts
// and receivers, and the service-role-only RPCs.

func newAlertName(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

func newFingerprint(t *testing.T) string {
	t.Helper()

	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand failed: %v", err)
	}

	return hex.EncodeToString(b)
}

// alertJSON is one ingest_alerts item. A zero endsIn leaves ends_at out;
// a negative one resolves.
func alertJSON(fingerprint string, labels map[string]string, endsIn time.Duration) map[string]any {
	item := map[string]any{"fingerprint": fingerprint, "labels": labels}
	if endsIn != 0 {
		item["ends_at"] = time.Now().Add(endsIn).UTC().Format(time.RFC3339Nano)
	}

	return item
}

type ingestCounts struct {
	Created   int `json:"created"`
	Refreshed int `json:"refreshed"`
	Resolved  int `json:"resolved"`
	Ignored   int `json:"ignored"`
}

// ingestAsService calls ingest_alerts as service_role in a transaction of its own.
func ingestAsService(t *testing.T, items ...map[string]any) ingestCounts {
	t.Helper()

	var raw []byte
	if err := execWithContext(t, GetTestDB(t), []SetContextFunc{setServiceRoleContext()}, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT api.ingest_alerts($1::jsonb, 'core:test')`, mustJSON(items)).Scan(&raw)
	}); err != nil {
		t.Fatalf("ingest_alerts failed: %v", err)
	}

	var counts ingestCounts
	if err := json.Unmarshal(raw, &counts); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}

	return counts
}

type alertRow struct {
	ID      int64
	State   string
	Source  string
	StaleAt sql.NullTime
}

// latestAlert returns the newest row of a fingerprint.
func latestAlert(t *testing.T, fingerprint string) alertRow {
	t.Helper()

	var r alertRow
	if err := GetTestDB(t).QueryRow(`
		SELECT id, state, source, stale_at FROM api.alerts WHERE fingerprint = $1 ORDER BY id DESC LIMIT 1`,
		fingerprint).Scan(&r.ID, &r.State, &r.Source, &r.StaleAt); err != nil {
		t.Fatalf("read alert %s: %v", fingerprint, err)
	}

	return r
}

// notificationEvents lists the events queued for an alert name, oldest first.
func notificationEvents(t *testing.T, alertname string) []string {
	t.Helper()

	rows, err := GetTestDB(t).Query(`
		SELECT n.event FROM api.alert_notifications n JOIN api.alerts a ON a.id = n.alert_id
		WHERE a.alertname = $1 ORDER BY n.id`, alertname)
	if err != nil {
		t.Fatalf("read notifications: %v", err)
	}
	defer rows.Close()

	var events []string

	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			t.Fatalf("scan: %v", err)
		}

		events = append(events, e)
	}

	return events
}

// createReceiver stores an alert receiver as postgres and removes it, and the
// alerts named alertname, when the test ends.
func createReceiver(t *testing.T, workspace, url string, matchLabels map[string]string, cleanupAlertname string) int {
	t.Helper()

	db := GetTestDB(t)

	var id int
	if err := db.QueryRow(`
		INSERT INTO api.alert_receivers (api_version, kind, metadata, spec)
		VALUES ('v1', 'AlertReceiver',
			ROW($1, NULL, $2, NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata,
			ROW('webhook', TRUE, $3::jsonb, $4::jsonb)::api.alert_receiver_spec)
		RETURNING id`,
		newAlertName("recv"), nullIfEmpty(workspace), mustJSON(map[string]any{"url": url, "secret": "s3cret"}),
		mustJSON(matchLabels)).Scan(&id); err != nil {
		t.Fatalf("create receiver: %v", err)
	}

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.alerts WHERE alertname = $1`, cleanupAlertname)
		_, _ = db.Exec(`DELETE FROM api.alert_receivers WHERE id = $1`, id)
	})

	return id
}

func markStale(t *testing.T, fingerprint string) int {
	t.Helper()

	db := GetTestDB(t)
	if _, err := db.Exec(`UPDATE api.alerts SET ends_at = now() - interval '1 second'
		WHERE fingerprint = $1 AND state = 'firing'`, fingerprint); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	var marked int
	if err := db.QueryRow(`SELECT api.mark_stale_alerts(1000)`).Scan(&marked); err != nil {
		t.Fatalf("mark_stale_alerts: %v", err)
	}

	return marked
}

func TestAlertIngest_Lifecycle(t *testing.T) {
	name := newAlertName("lifecycle")
	createReceiver(t, "", "http://127.0.0.1:1/hook", map[string]string{"alertname": name}, name)

	labels := map[string]string{"alertname": name, "workspace": "default", "endpoint": "qwen"}
	fp := newFingerprint(t)

	if got := ingestAsService(t, alertJSON(fp, labels, 0)); got != (ingestCounts{Created: 1}) {
		t.Fatalf("first firing = %+v, want created 1", got)
	}

	first := latestAlert(t, fp)
	if first.State != "firing" || first.Source != "core:test" {
		t.Fatalf("first row = %+v, want firing from core:test", first)
	}

	if got := ingestAsService(t, alertJSON(fp, labels, 10*time.Minute)); got != (ingestCounts{Refreshed: 1}) {
		t.Fatalf("refresh = %+v, want refreshed 1", got)
	}

	if marked := markStale(t, fp); marked < 1 {
		t.Fatalf("mark_stale_alerts marked %d, want at least 1", marked)
	}

	stale := latestAlert(t, fp)
	if stale.ID != first.ID || stale.State != "stale" || !stale.StaleAt.Valid {
		t.Fatalf("after lease expiry = %+v, want the same row stale with stale_at", stale)
	}

	// A stale alert never closes by itself; a new report brings the same row back.
	if marked := markStale(t, fp); marked != 0 {
		t.Errorf("a stale alert was marked again (%d)", marked)
	}

	if got := ingestAsService(t, alertJSON(fp, labels, 0)); got != (ingestCounts{Refreshed: 1}) {
		t.Fatalf("refresh of stale = %+v, want refreshed 1", got)
	}

	back := latestAlert(t, fp)
	if back.ID != first.ID || back.State != "firing" || back.StaleAt.Valid {
		t.Fatalf("after refresh = %+v, want the same row firing without stale_at", back)
	}

	markStale(t, fp)

	if got := ingestAsService(t, alertJSON(fp, labels, -time.Second)); got != (ingestCounts{Resolved: 1}) {
		t.Fatalf("resolve of stale = %+v, want resolved 1", got)
	}

	if r := latestAlert(t, fp); r.ID != first.ID || r.State != "resolved" {
		t.Fatalf("after resolve = %+v, want the same row resolved", r)
	}

	if got := ingestAsService(t, alertJSON(fp, labels, -time.Second)); got != (ingestCounts{Ignored: 1}) {
		t.Fatalf("second resolve = %+v, want ignored 1", got)
	}

	if got := ingestAsService(t, alertJSON(fp, labels, 0)); got != (ingestCounts{Created: 1}) {
		t.Fatalf("firing after resolve = %+v, want created 1", got)
	}

	if r := latestAlert(t, fp); r.ID == first.ID || r.State != "firing" {
		t.Fatalf("firing after resolve = %+v, want a new firing row", r)
	}

	want := []string{"firing", "stale", "firing", "stale", "resolved", "firing"}
	if got := notificationEvents(t, name); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("notifications = %v, want %v (only a refresh of a stale alert notifies)", got, want)
	}
}

// Receivers get the alerts of their workspace, global receivers all of them,
// and match_labels narrows both.
func TestAlertIngest_ReceiverMatching(t *testing.T) {
	name := newAlertName("matching")
	db := GetTestDB(t)

	global := createReceiver(t, "", "http://127.0.0.1:1/g", map[string]string{"alertname": name}, name)
	inWs := createReceiver(t, "default", "http://127.0.0.1:1/w", map[string]string{"alertname": name}, name)
	otherWs := createReceiver(t, "other-ws", "http://127.0.0.1:1/o", map[string]string{"alertname": name}, name)
	critical := createReceiver(t, "", "http://127.0.0.1:1/c",
		map[string]string{"alertname": name, "severity": "critical"}, name)

	ingestAsService(t,
		alertJSON(newFingerprint(t), map[string]string{"alertname": name, "workspace": "default"}, 0),
		alertJSON(newFingerprint(t), map[string]string{"alertname": name, "severity": "critical"}, 0))

	got := map[int]int{}

	rows, err := db.Query(`SELECT n.receiver_id, count(*) FROM api.alert_notifications n
		JOIN api.alerts a ON a.id = n.alert_id WHERE a.alertname = $1 GROUP BY 1`, name)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id, n int
		if err := rows.Scan(&id, &n); err != nil {
			t.Fatalf("scan: %v", err)
		}

		got[id] = n
	}

	want := map[int]int{global: 2, inWs: 1, critical: 1}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("notifications per receiver = %v, want %v (other workspace %d gets none)", got, want, otherWs)
	}
}

func TestAlertIngest_ValidationRejectsTheWholeBatch(t *testing.T) {
	token := adminToken(t)
	name := newAlertName("invalid")

	t.Cleanup(func() {
		_, _ = GetTestDB(t).Exec(`DELETE FROM api.alerts WHERE alertname = $1`, name)
	})

	valid := alertJSON(newFingerprint(t), map[string]string{"alertname": name}, 0)

	for _, tc := range []struct {
		name   string
		alerts any
		code   string
	}{
		{"not an array", map[string]any{}, "10345"},
		{"no alertname", []any{valid, alertJSON(newFingerprint(t), map[string]string{"x": "y"}, 0)}, "10347"},
		{"non-string label", []any{valid, map[string]any{"fingerprint": newFingerprint(t),
			"labels": map[string]any{"alertname": name, "n": 1}}}, "10348"},
		{"bad fingerprint", []any{valid, alertJSON("XYZ", map[string]string{"alertname": name}, 0)}, "10349"},
		{"non-string annotation", []any{valid, map[string]any{"fingerprint": newFingerprint(t),
			"labels": map[string]string{"alertname": name}, "annotations": map[string]any{"a": true}}}, "10352"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := postgrestAs(t, token, http.MethodPost, "/rpc/ingest_alerts",
				mustJSON(map[string]any{"p_alerts": tc.alerts}))
			if code != http.StatusBadRequest || !strings.Contains(raw, `"code":"`+tc.code+`"`) {
				t.Errorf("HTTP %d %s, want 400 with code %s", code, raw, tc.code)
			}
		})
	}

	var n int
	if err := GetTestDB(t).QueryRow(`SELECT count(*) FROM api.alerts WHERE alertname = $1`, name).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}

	if n != 0 {
		t.Errorf("%d alerts stored from rejected batches", n)
	}

	many := make([]any, 1001)
	for i := range many {
		many[i] = valid
	}

	if code, raw := postgrestAs(t, token, http.MethodPost, "/rpc/ingest_alerts",
		mustJSON(map[string]any{"p_alerts": many})); code != http.StatusBadRequest || !strings.Contains(raw, `"10346"`) {
		t.Errorf("1001 alerts = HTTP %d %s, want 400 with code 10346", code, raw)
	}
}

func TestAlertIngest_Permission(t *testing.T) {
	name := newAlertName("perm")
	db := GetTestDB(t)

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.alerts WHERE alertname = $1`, name)
	})

	reader := userTokenWithPermissions(t, "alert-reader", []string{"alert:read"})
	writer := userTokenWithPermissions(t, "alert-writer", []string{"alert:create"})

	for _, labels := range []map[string]string{
		{"alertname": name, "workspace": "default"},
		{"alertname": name},
	} {
		body := mustJSON(map[string]any{"p_alerts": []any{alertJSON(newFingerprint(t), labels, 0)}})

		if code, raw := postgrestAs(t, reader, http.MethodPost, "/rpc/ingest_alerts", body); code != http.StatusForbidden ||
			!strings.Contains(raw, `"10350"`) {
			t.Errorf("without alert:create %v = HTTP %d %s, want 403 with code 10350", labels, code, raw)
		}

		if code, raw := postgrestAs(t, "", http.MethodPost, "/rpc/ingest_alerts", body); code != http.StatusUnauthorized &&
			code != http.StatusForbidden {
			t.Errorf("anonymous %v = HTTP %d %s, want 401 or 403", labels, code, raw)
		}
	}

	// A user cannot claim to be a core rule.
	fp := newFingerprint(t)
	body := mustJSON(map[string]any{
		"p_alerts": []any{alertJSON(fp, map[string]string{"alertname": name, "workspace": "default"}, 0)},
		"p_source": "core:endpoint-unavailable",
	})

	if code, raw := postgrestAs(t, writer, http.MethodPost, "/rpc/ingest_alerts", body); code != http.StatusOK ||
		!strings.Contains(raw, `"created": 1`) {
		t.Fatalf("with alert:create = HTTP %d %s, want 200 creating 1", code, raw)
	}

	if r := latestAlert(t, fp); r.Source != alert.SourceExternal {
		t.Errorf("source = %q, want %q", r.Source, alert.SourceExternal)
	}
}

func TestAlertRead_RLS(t *testing.T) {
	name := newAlertName("rls")
	db := GetTestDB(t)

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.alerts WHERE alertname = $1`, name)
	})

	ingestAsService(t,
		alertJSON(newFingerprint(t), map[string]string{"alertname": name, "workspace": "default"}, 0),
		alertJSON(newFingerprint(t), map[string]string{"alertname": name}, 0))

	path := "/alerts?alertname=eq." + name

	count := func(token string) (int, string) {
		code, raw := postgrestAs(t, token, http.MethodGet, path, "")
		if code != http.StatusOK {
			return -code, raw
		}

		var rows []map[string]any
		if err := json.Unmarshal([]byte(raw), &rows); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}

		return len(rows), raw
	}

	if n, raw := count(adminToken(t)); n != 2 {
		t.Errorf("admin sees %d alerts, want 2: %s", n, raw)
	}

	if n, raw := count(userTokenWithPermissions(t, "alert-rls-reader", []string{"alert:read"})); n != 2 {
		t.Errorf("a global alert:read holder sees %d alerts, want 2: %s", n, raw)
	}

	if n, raw := count(userTokenWithPermissions(t, "alert-rls-none", []string{"endpoint:read"})); n != 0 {
		t.Errorf("a user without alert:read sees %d alerts, want 0: %s", n, raw)
	}

	if n, _ := count(""); n > 0 {
		t.Errorf("anonymous sees %d alerts", n)
	}

	// Alerts are written only through ingest_alerts.
	admin := adminToken(t)
	if code, raw := postgrestAs(t, admin, http.MethodPost, "/alerts", mustJSON(map[string]any{
		"fingerprint": newFingerprint(t), "alertname": name, "labels": map[string]string{"alertname": name},
		"state": "firing", "starts_at": "2026-01-01T00:00:00Z", "ends_at": "2026-01-01T00:00:00Z",
		"last_received_at": "2026-01-01T00:00:00Z", "source": "external",
	})); code < 400 {
		t.Errorf("direct insert = HTTP %d %s, want a rejection", code, raw)
	}

	if code, raw := postgrestAs(t, admin, http.MethodPatch, path, `{"state":"resolved"}`); code < 400 {
		t.Errorf("direct update = HTTP %d %s, want a rejection", code, raw)
	}
}

func TestAlertServiceRPCs_DeniedToUsers(t *testing.T) {
	admin := adminToken(t)

	for rpc, params := range map[string]map[string]any{
		"mark_stale_alerts":           {"p_limit": 1},
		"claim_alert_notifications":   {"p_limit": 1},
		"complete_alert_notification": {"p_id": 0, "p_status": "delivered"},
		"cleanup_resolved_alerts":     {"p_older_than": "30 days"},
		"cleanup_alert_notifications": {"p_older_than": "7 days"},
		"enqueue_alert_notifications": {"p_alert": map[string]any{}, "p_event": "firing"},
	} {
		for who, token := range map[string]string{"admin": admin, "anonymous": ""} {
			code, raw := postgrestAs(t, token, http.MethodPost, "/rpc/"+rpc, mustJSON(params))
			if code != http.StatusUnauthorized && code != http.StatusForbidden && code != http.StatusNotFound {
				t.Errorf("%s as %s = HTTP %d %s, want a denial", rpc, who, code, raw)
			}
		}
	}

	var marked int
	if err := NewTestStorage(t).CallDatabaseFunction("mark_stale_alerts", map[string]any{"p_limit": 1000}, &marked); err != nil {
		t.Errorf("mark_stale_alerts as service_role failed: %v", err)
	}
}

// The outbox end to end: ingest through the service storage, claim, deliver
// to a webhook, retry and dead-letter.
func TestAlertOutbox_DeliveryThroughService(t *testing.T) {
	name := newAlertName("outbox")
	db := GetTestDB(t)
	svc := NewTestStorage(t)

	var (
		mu       sync.Mutex
		received []map[string]string
		fail     = true
	)

	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		mu.Lock()
		defer mu.Unlock()

		received = append(received, map[string]string{
			"event":     r.Header.Get(alert.HeaderEvent),
			"signature": r.Header.Get(alert.HeaderSignature),
			"body":      string(body),
		})

		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}))
	defer hook.Close()

	ok := createReceiver(t, "default", hook.URL, map[string]string{"alertname": name}, name)
	disabled := createReceiver(t, "", hook.URL, map[string]string{"alertname": name}, name)

	res, err := alert.Ingest(svc, []alert.PostableAlert{{
		Labels:      map[string]string{"alertname": name, "workspace": "default", "endpoint": "qwen"},
		Annotations: map[string]string{"summary": "down"},
	}}, "core:test")
	if err != nil || res.Created != 1 {
		t.Fatalf("Ingest = %+v, %v; want created 1", res, err)
	}

	if _, err := db.Exec(`UPDATE api.alert_receivers SET spec.enabled = FALSE WHERE id = $1`, disabled); err != nil {
		t.Fatalf("disable receiver: %v", err)
	}

	d := alert.NewDispatcher(svc)

	if n, err := d.RunOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("first RunOnce = %d, %v; want 1 claimed", n, err)
	}

	status := func(receiver int) (string, int) {
		var s string
		var attempts int
		if err := db.QueryRow(`SELECT status, attempts FROM api.alert_notifications WHERE receiver_id = $1`,
			receiver).Scan(&s, &attempts); err != nil {
			t.Fatalf("read notification: %v", err)
		}

		return s, attempts
	}

	if s, a := status(disabled); s != "dead" || a != 0 {
		t.Errorf("disabled receiver notification = %s after %d attempts, want dead untried", s, a)
	}

	if s, a := status(ok); s != "pending" || a != 1 {
		t.Errorf("after a 503 = %s after %d attempts, want pending after 1", s, a)
	}

	// The retry is not due yet, and a lease keeps a claim from being taken twice.
	if n, _ := d.RunOnce(context.Background()); n != 0 {
		t.Errorf("RunOnce before the retry is due claimed %d", n)
	}

	mu.Lock()
	fail = false
	mu.Unlock()

	if _, err := db.Exec(`UPDATE api.alert_notifications SET next_attempt_at = now() WHERE receiver_id = $1`, ok); err != nil {
		t.Fatalf("make due: %v", err)
	}

	if n, err := d.RunOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("retry RunOnce = %d, %v; want 1 claimed", n, err)
	}

	if s, a := status(ok); s != "delivered" || a != 2 {
		t.Errorf("after a 200 = %s after %d attempts, want delivered after 2", s, a)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(received) != 2 {
		t.Fatalf("webhook got %d requests, want 2", len(received))
	}

	last := received[1]
	if last["event"] != alert.EventFiring || !strings.HasPrefix(last["signature"], "t=") {
		t.Errorf("headers = %v, want a signed firing event", last)
	}

	var msg alert.WebhookMessage
	if err := json.Unmarshal([]byte(last["body"]), &msg); err != nil {
		t.Fatalf("decode webhook body: %v", err)
	}

	if msg.Status != "firing" || len(msg.Alerts) != 1 || msg.Alerts[0].Labels["endpoint"] != "qwen" ||
		msg.Alerts[0].Annotations["summary"] != "down" || msg.Alerts[0].StartsAt.IsZero() {
		t.Errorf("webhook message = %+v", msg)
	}
}

func TestAlertCleanup_KeepsActiveAlerts(t *testing.T) {
	name := newAlertName("cleanup")
	db := GetTestDB(t)

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.alerts WHERE alertname = $1`, name)
	})

	insert := func(state string, resolvedAgo string) {
		t.Helper()

		if _, err := db.Exec(`
			INSERT INTO api.alerts (fingerprint, alertname, labels, state, starts_at, ends_at, last_received_at,
				stale_at, resolved_at, source)
			VALUES ($1, $2, jsonb_build_object('alertname', $2::text), $3,
				now() - interval '90 days', now() - interval '60 days', now() - interval '60 days',
				CASE WHEN $3 = 'stale' THEN now() - interval '60 days' END,
				CASE WHEN $3 = 'resolved' THEN now() - $4::interval END, 'external')`,
			newFingerprint(t), name, state, resolvedAgo); err != nil {
			t.Fatalf("seed %s alert: %v", state, err)
		}
	}

	insert("resolved", "31 days")
	insert("resolved", "1 day")
	insert("stale", "0")
	insert("firing", "0")

	var deleted int
	if err := NewTestStorage(t).CallDatabaseFunction("cleanup_resolved_alerts",
		map[string]any{"p_older_than": "30 days", "p_batch_size": 1000}, &deleted); err != nil {
		t.Fatalf("cleanup_resolved_alerts: %v", err)
	}

	rows, err := db.Query(`SELECT state FROM api.alerts WHERE alertname = $1 ORDER BY state`, name)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	defer rows.Close()

	var left []string

	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatalf("scan: %v", err)
		}

		left = append(left, s)
	}

	if strings.Join(left, ",") != "firing,resolved,stale" {
		t.Errorf("left after cleanup = %v, want firing, the recent resolved and stale", left)
	}
}

func TestAlertReceiver_Validation(t *testing.T) {
	token := adminToken(t)

	receiver := func(name string, spec map[string]any) string {
		return mustJSON(map[string]any{"api_version": "v1", "kind": "AlertReceiver",
			"metadata": map[string]any{"name": name}, "spec": spec})
	}

	webhook := func(extra map[string]any) map[string]any {
		w := map[string]any{"url": "https://hooks.example.com/x"}
		for k, v := range extra {
			w[k] = v
		}

		return w
	}

	for _, tc := range []struct {
		name string
		spec map[string]any
		code string
	}{
		{"unknown type", map[string]any{"type": "email", "webhook": webhook(nil)}, "10339"},
		{"no url", map[string]any{"type": "webhook", "webhook": map[string]any{}}, "10340"},
		{"bad url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "ftp://x"}}, "10341"},
		{"timeout too long", map[string]any{"type": "webhook", "webhook": webhook(map[string]any{"timeout_seconds": 61})}, "10342"},
		{"secret not a string", map[string]any{"type": "webhook", "webhook": webhook(map[string]any{"secret": 1})}, "10343"},
		{"match_labels not strings", map[string]any{"type": "webhook", "webhook": webhook(nil),
			"match_labels": map[string]any{"a": 1}}, "10344"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := postgrestAs(t, token, http.MethodPost, "/alert_receivers", receiver(newAlertName("bad"), tc.spec))
			if code != http.StatusBadRequest || !strings.Contains(raw, `"code":"`+tc.code+`"`) {
				t.Errorf("HTTP %d %s, want 400 with code %s", code, raw, tc.code)
			}
		})
	}

	name := newAlertName("good")
	code, raw := postgrestAs(t, token, http.MethodPost, "/alert_receivers",
		receiver(name, map[string]any{"type": "webhook", "webhook": webhook(nil)}))

	t.Cleanup(func() {
		_, _ = GetTestDB(t).Exec(`DELETE FROM api.alert_receivers WHERE (metadata).name = $1`, name)
	})

	if code != http.StatusCreated || !strings.Contains(raw, `"enabled":true`) {
		t.Fatalf("valid receiver = HTTP %d %s, want 201 enabled by default", code, raw)
	}

	if code, raw := postgrestAs(t, userTokenWithPermissions(t, "alert-recv-none", []string{"alert:read"}),
		http.MethodGet, "/alert_receivers?metadata->>name=eq."+name, ""); code != http.StatusOK || raw != "[]" {
		t.Errorf("a user without alert_receiver:read = HTTP %d %s, want an empty list", code, raw)
	}

	if code, raw := postgrestAs(t, userTokenWithPermissions(t, "alert-recv-ro", []string{"alert_receiver:read"}),
		http.MethodPost, "/alert_receivers", receiver(newAlertName("ro"),
			map[string]any{"type": "webhook", "webhook": webhook(nil)})); code < 400 {
		t.Errorf("a user without alert_receiver:create = HTTP %d %s, want a rejection", code, raw)
	}
}

func TestAlertPermissions_GrantedToAdmin(t *testing.T) {
	var missing []string
	if err := GetTestDB(t).QueryRow(`
		SELECT COALESCE(array_agg(p::text), '{}') FROM unnest(ARRAY[
			'alert:read', 'alert:create', 'alert_receiver:read', 'alert_receiver:create',
			'alert_receiver:update', 'alert_receiver:delete']::api.permission_action[]) p
		WHERE NOT EXISTS (
			SELECT 1 FROM api.roles r WHERE (r.metadata).name = 'admin' AND p = ANY((r.spec).permissions))`,
	).Scan(pq.Array(&missing)); err != nil {
		t.Fatalf("query: %v", err)
	}

	if len(missing) != 0 {
		t.Errorf("admin lacks %v", missing)
	}
}
