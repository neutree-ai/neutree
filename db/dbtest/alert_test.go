package dbtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lib/pq"

	"github.com/neutree-ai/neutree/internal/alert"
	"github.com/neutree-ai/neutree/internal/alert/rules"
	"github.com/neutree-ai/neutree/pkg/i18n"
)

// These tests cover the alert tables of migration 161: ingest semantics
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

// alertJSON is one firing ingest_alerts item.
func alertJSON(fingerprint string, labels map[string]string) map[string]any {
	return map[string]any{"fingerprint": fingerprint, "labels": labels}
}

// resolveJSON is one resolving ingest_alerts item.
func resolveJSON(fingerprint string, labels map[string]string) map[string]any {
	return map[string]any{"fingerprint": fingerprint, "labels": labels, "resolved": true}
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

// testWebhookSecret is a Standard Webhooks secret: whsec_ + base64 key.
const testWebhookSecret = "whsec_dGVzdC1zZWNyZXQta2V5LTAxMjM0NTY3ODk="

// createReceiver stores an alert receiver as postgres and removes it, and the
// alerts named cleanupAlertname, when the test ends.
func createReceiver(t *testing.T, url string, matchLabels map[string]string, cleanupAlertname string) int {
	t.Helper()

	return createReceiverIn(t, i18n.Fallback, url, matchLabels, cleanupAlertname)
}

func createReceiverIn(t *testing.T, locale, url string, matchLabels map[string]string, cleanupAlertname string) int {
	t.Helper()

	db := GetTestDB(t)

	var id int
	// The key PostgREST passes, so neutree-core can decrypt the secret.
	if err := execWithContext(t, db, []SetContextFunc{setJwtSecretContextTo(TestJWTSecret)}, func(tx *sql.Tx) error {
		return tx.QueryRow(`
		INSERT INTO api.alert_receivers (api_version, kind, metadata, spec)
		VALUES ('v1', 'AlertReceiver',
			ROW($1, NULL, NULL, NULL, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '{}'::json, '{}'::json)::api.metadata,
			ROW('webhook', TRUE, $2::jsonb, $3::jsonb, $4)::api.alert_receiver_spec)
		RETURNING id`,
			newAlertName("recv"), mustJSON(map[string]any{"url": url, "secret": testWebhookSecret}),
			mustJSON(matchLabels), locale).Scan(&id)
	}); err != nil {
		t.Fatalf("create receiver: %v", err)
	}

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.alerts WHERE alertname = $1`, cleanupAlertname)
		_, _ = db.Exec(`DELETE FROM api.alert_receivers WHERE id = $1`, id)
	})

	return id
}

// latestAlertID returns the id of the newest alert named alertname.
func latestAlertID(t *testing.T, alertname string) int64 {
	t.Helper()

	var id int64
	if err := GetTestDB(t).QueryRow(`SELECT max(id) FROM api.alerts WHERE alertname = $1`, alertname).Scan(&id); err != nil {
		t.Fatalf("read alert id: %v", err)
	}

	return id
}

// newPrivateAddressServer serves handler on a non-loopback address of this
// host, since neutree-core never connects to loopback.
func newPrivateAddressServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("list interface addresses: %v", err)
	}

	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP.To4() == nil || ipNet.IP.IsLoopback() || ipNet.IP.IsLinkLocalUnicast() {
			continue
		}

		l, err := net.Listen("tcp", net.JoinHostPort(ipNet.IP.String(), "0"))
		if err != nil {
			continue
		}

		srv := httptest.NewUnstartedServer(handler)
		srv.Listener = l
		srv.Start()

		return srv
	}

	t.Skip("no non-loopback IPv4 address to serve a webhook on")

	return nil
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
	createReceiver(t, "http://192.0.2.1:1/hook", map[string]string{"alertname": name}, name)

	labels := map[string]string{"alertname": name, "workspace": "default", "endpoint": "qwen"}
	fp := newFingerprint(t)

	if got := ingestAsService(t, alertJSON(fp, labels)); got != (ingestCounts{Created: 1}) {
		t.Fatalf("first firing = %+v, want created 1", got)
	}

	first := latestAlert(t, fp)
	if first.State != "firing" || first.Source != "core:test" {
		t.Fatalf("first row = %+v, want firing from core:test", first)
	}

	if got := ingestAsService(t, alertJSON(fp, labels)); got != (ingestCounts{Refreshed: 1}) {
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

	if got := ingestAsService(t, alertJSON(fp, labels)); got != (ingestCounts{Refreshed: 1}) {
		t.Fatalf("refresh of stale = %+v, want refreshed 1", got)
	}

	back := latestAlert(t, fp)
	if back.ID != first.ID || back.State != "firing" || back.StaleAt.Valid {
		t.Fatalf("after refresh = %+v, want the same row firing without stale_at", back)
	}

	markStale(t, fp)

	if got := ingestAsService(t, resolveJSON(fp, labels)); got != (ingestCounts{Resolved: 1}) {
		t.Fatalf("resolve of stale = %+v, want resolved 1", got)
	}

	if r := latestAlert(t, fp); r.ID != first.ID || r.State != "resolved" {
		t.Fatalf("after resolve = %+v, want the same row resolved", r)
	}

	if got := ingestAsService(t, resolveJSON(fp, labels)); got != (ingestCounts{Ignored: 1}) {
		t.Fatalf("second resolve = %+v, want ignored 1", got)
	}

	if got := ingestAsService(t, alertJSON(fp, labels)); got != (ingestCounts{Created: 1}) {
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

// A resolve is explicit and closes the alert at the database's time, so a
// sender whose clock runs ahead cannot turn a recovery into a firing alert.
func TestAlertIngest_ResolveUsesDatabaseTime(t *testing.T) {
	name := newAlertName("skew")
	labels := map[string]string{"alertname": name}
	fp := newFingerprint(t)

	t.Cleanup(func() {
		_, _ = GetTestDB(t).Exec(`DELETE FROM api.alerts WHERE alertname = $1`, name)
	})

	ahead := time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)
	resolve := map[string]any{"fingerprint": fp, "labels": labels, "resolved": true, "ends_at": ahead}

	if got := ingestAsService(t, resolve); got != (ingestCounts{Ignored: 1}) {
		t.Fatalf("resolve without an open alert = %+v, want ignored 1", got)
	}

	var rows int
	if err := GetTestDB(t).QueryRow(`SELECT count(*) FROM api.alerts WHERE fingerprint = $1`, fp).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows after a resolve without an open alert = %d (%v), want 0", rows, err)
	}

	ingestAsService(t, alertJSON(fp, labels))

	if got := ingestAsService(t, resolve); got != (ingestCounts{Resolved: 1}) {
		t.Fatalf("resolve from a sender ahead of the database = %+v, want resolved 1", got)
	}

	var endsAtPast bool
	if err := GetTestDB(t).QueryRow(`SELECT state = 'resolved' AND ends_at <= now() FROM api.alerts WHERE fingerprint = $1`,
		fp).Scan(&endsAtPast); err != nil || !endsAtPast {
		t.Errorf("resolved row has a sender-supplied end (%v), want resolved at the database's time", err)
	}
}

// A receiver matches when its match_labels are a subset of the alert's
// labels; workspace is an ordinary label, so a global alert (no workspace)
// reaches only receivers that do not name one.
func TestAlertIngest_ReceiverMatching(t *testing.T) {
	name := newAlertName("matching")
	db := GetTestDB(t)

	all := createReceiver(t, "http://192.0.2.1:1/g", map[string]string{"alertname": name}, name)
	inWs := createReceiver(t, "http://192.0.2.1:1/w", map[string]string{"alertname": name, "workspace": "default"}, name)
	otherWs := createReceiver(t, "http://192.0.2.1:1/o", map[string]string{"alertname": name, "workspace": "other-ws"}, name)
	critical := createReceiver(t, "http://192.0.2.1:1/c",
		map[string]string{"alertname": name, "severity": "critical"}, name)

	ingestAsService(t,
		alertJSON(newFingerprint(t), map[string]string{"alertname": name, "workspace": "default"}),
		alertJSON(newFingerprint(t), map[string]string{"alertname": name, "severity": "critical"}))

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

	want := map[int]int{all: 2, inWs: 1, critical: 1}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("notifications per receiver = %v, want %v (other workspace %d gets none)", got, want, otherWs)
	}
}

func TestAlertIngest_ValidationRejectsTheWholeBatch(t *testing.T) {
	name := newAlertName("invalid")

	t.Cleanup(func() {
		_, _ = GetTestDB(t).Exec(`DELETE FROM api.alerts WHERE alertname = $1`, name)
	})

	valid := alertJSON(newFingerprint(t), map[string]string{"alertname": name})

	for _, tc := range []struct {
		name   string
		alerts any
		code   string
	}{
		{"no alertname", []any{valid, alertJSON(newFingerprint(t), map[string]string{"x": "y"})}, "10347"},
		{"non-string label", []any{valid, map[string]any{"fingerprint": newFingerprint(t),
			"labels": map[string]any{"alertname": name, "n": 1}}}, "10348"},
		{"bad fingerprint", []any{valid, alertJSON("XYZ", map[string]string{"alertname": name})}, "10349"},
		{"non-string annotation", []any{valid, map[string]any{"fingerprint": newFingerprint(t),
			"labels": map[string]string{"alertname": name}, "annotations": map[string]any{"a": true}}}, "10361"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := execWithContext(t, GetTestDB(t), []SetContextFunc{setServiceRoleContext()}, func(tx *sql.Tx) error {
				_, err := tx.Exec(`SELECT api.ingest_alerts($1::jsonb, 'core:test')`, mustJSON(tc.alerts))
				return err
			})
			if err == nil || !strings.Contains(err.Error(), `"code": "`+tc.code+`"`) {
				t.Errorf("ingest_alerts error = %v, want code %s", err, tc.code)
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
}

func TestAlertRead_RLS(t *testing.T) {
	name := newAlertName("rls")
	db := GetTestDB(t)

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.alerts WHERE alertname = $1`, name)
	})

	ingestAsService(t,
		alertJSON(newFingerprint(t), map[string]string{"alertname": name, "workspace": "default"}),
		alertJSON(newFingerprint(t), map[string]string{"alertname": name}))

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
		"last_received_at": "2026-01-01T00:00:00Z", "source": "core:test",
	})); code < 400 {
		t.Errorf("direct insert = HTTP %d %s, want a rejection", code, raw)
	}

	if code, raw := postgrestAs(t, admin, http.MethodPatch, path, `{"state":"resolved"}`); code < 400 {
		t.Errorf("direct update = HTTP %d %s, want a rejection", code, raw)
	}
}

// Permission checks that depend on the workspace: a NULL workspace may pass for
// a caller who is limited to one, and must not open the others.
func TestAlertRead_RLSPerWorkspace(t *testing.T) {
	db := GetTestDB(t)
	name := newAlertName("rls-ws")

	for _, tc := range []struct {
		name  string
		allow string // body of check_role_binding
		want  string
	}{
		{"one workspace and the NULL check", "workspace IS NULL OR workspace = 'ws-b'", "<global>,ws-b"},
		{"one workspace only", "workspace IS NOT DISTINCT FROM 'ws-b'", "ws-b"},
		{"first and last workspace", "workspace IN ('ws-a', 'ws-c')", "ws-a,ws-c"},
		{"NULL check only", "workspace IS NULL", "<global>"},
		{"every workspace", "TRUE", "<global>,ws-a,ws-b,ws-c"},
		{"nothing", "FALSE", ""},
		{"another permission", "required_permission <> 'alert:read'", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := db.Begin()
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			// Also restores check_role_binding.
			defer func() { _ = tx.Rollback() }()

			for _, stmt := range []string{
				`INSERT INTO api.alerts (fingerprint, workspace, alertname, labels, state, starts_at, ends_at, last_received_at, source)
				SELECT md5(ws || n), NULLIF(ws, ''), '` + name + `', '{}', 'resolved', now(), now(), now(), 'core:test'
				FROM unnest(ARRAY['', 'ws-a', 'ws-b', 'ws-c']) ws, generate_series(1, 2) n`,
				`CREATE OR REPLACE FUNCTION api.check_role_binding(
					user_uuid UUID, required_permission api.permission_action, workspace TEXT DEFAULT NULL)
				RETURNS BOOLEAN AS $$ BEGIN RETURN ` + tc.allow + `; END; $$ LANGUAGE plpgsql SECURITY DEFINER`,
				`SET LOCAL ROLE api_user`,
				`SET LOCAL request.jwt.claim.sub = '00000000-0000-0000-0000-000000000001'`,
			} {
				if _, err := tx.Exec(stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}

			var (
				got  string
				rows int
			)

			if err := tx.QueryRow(`
				SELECT COALESCE(string_agg(DISTINCT COALESCE(workspace, '<global>'), ',' ORDER BY COALESCE(workspace, '<global>')), ''),
					count(*)
				FROM api.alerts WHERE alertname = $1`, name).Scan(&got, &rows); err != nil {
				t.Fatalf("read alerts: %v", err)
			}

			want := 0
			if tc.want != "" {
				want = 2 * (strings.Count(tc.want, ",") + 1)
			}

			if got != tc.want || rows != want {
				t.Errorf("sees %d alerts of %q, want %d of %q", rows, got, want, tc.want)
			}
		})
	}
}

func TestAlertServiceRPCs_DeniedToUsers(t *testing.T) {
	admin := adminToken(t)

	for rpc, params := range map[string]map[string]any{
		"ingest_alerts":               {"p_alerts": []any{}, "p_source": "core:test"},
		"mark_stale_alerts":           {"p_limit": 1},
		"claim_alert_notifications":   {"p_limit": 1},
		"complete_alert_notification": {"p_id": 0, "p_status": "delivered"},
		"cleanup_resolved_alerts":     {"p_older_than": "365 days"},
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

	recorded := true
	if err := NewTestStorage(t).CallDatabaseFunction("complete_alert_notification",
		map[string]any{"p_id": 0, "p_status": "delivered"}, &recorded); err != nil || recorded {
		t.Errorf("complete_alert_notification of an unknown row = %t, %v; want false", recorded, err)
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

	hook := newPrivateAddressServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		mu.Lock()
		defer mu.Unlock()

		received = append(received, map[string]string{
			"id":        r.Header.Get(alert.HeaderWebhookID),
			"timestamp": r.Header.Get(alert.HeaderWebhookTimestamp),
			"signature": r.Header.Get(alert.HeaderWebhookSignature),
			"body":      string(body),
		})

		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}))
	defer hook.Close()

	// A test locale shows that delivery renders in the receiver's locale.
	if err := i18n.Register(fstest.MapFS{"xx-TEST.json": {Data: []byte(`{"nativeName": "Test", "alert": {
		"reason": {
			"probe_failed": {"summary": "T {{workspace}}/{{endpoint}}", "description": "T {{failures}} {{last_error}}"},
			"gateway_unreachable": {"summary": "T", "description": "T {{failures}} {{last_error}}"}},
		"stale": "T {{ends_at}}"}}`)}}); err != nil {
		t.Fatalf("register the test locale: %v", err)
	}

	ok := createReceiverIn(t, "xx-TEST", hook.URL, map[string]string{"alertname": name, "workspace": "default"}, name)
	disabled := createReceiver(t, hook.URL, map[string]string{"alertname": name}, name)

	if err := alert.Ingest(svc, []alert.Alert{{
		Labels:      map[string]string{"alertname": name, "workspace": "default", "endpoint": "qwen"},
		Annotations: map[string]string{"reason": rules.ReasonProbeFailed, "failures": "3", "last_error": "HTTP 503"},
	}}, "core:test"); err != nil {
		t.Fatalf("Ingest: %v", err)
	}

	if _, err := db.Exec(`UPDATE api.alert_receivers SET spec.enabled = FALSE WHERE id = $1`, disabled); err != nil {
		t.Fatalf("disable receiver: %v", err)
	}

	d := alert.NewDispatcher(svc, alert.Options{ConsoleURL: "http://console.test"})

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
	if last["id"] == "" || last["id"] != received[0]["id"] {
		t.Errorf("webhook-id = %q then %q, want the same id on a retry", received[0]["id"], last["id"])
	}

	ts, err := strconv.ParseInt(last["timestamp"], 10, 64)
	if err != nil {
		t.Fatalf("webhook-timestamp %q: %v", last["timestamp"], err)
	}

	if want, err := alert.Sign(testWebhookSecret, last["id"], ts, []byte(last["body"])); err != nil || last["signature"] != want {
		t.Errorf("webhook-signature = %q, want %q (%v)", last["signature"], want, err)
	}

	var msg alert.WebhookMessage
	if err := json.Unmarshal([]byte(last["body"]), &msg); err != nil {
		t.Fatalf("decode webhook body: %v", err)
	}

	alertID := latestAlertID(t, name)
	if msg.ExternalURL != "http://console.test" ||
		msg.Alerts[0].GeneratorURL != fmt.Sprintf("http://console.test/default/alerts?alert=%d", alertID) {
		t.Errorf("webhook links = %q, %q; want the console and the alert's detail", msg.ExternalURL, msg.Alerts[0].GeneratorURL)
	}

	if msg.Status != "firing" || msg.Locale != "xx-TEST" || len(msg.Alerts) != 1 || msg.Alerts[0].Labels["endpoint"] != "qwen" ||
		msg.Alerts[0].Annotations["summary"] != "T default/qwen" || msg.Alerts[0].StartsAt.IsZero() {
		t.Errorf("webhook message = %+v", msg)
	}

	var stored string
	if err := db.QueryRow(`SELECT annotations::text FROM api.alerts WHERE alertname = $1`, name).Scan(&stored); err != nil {
		t.Fatalf("read annotations: %v", err)
	}

	if strings.Contains(stored, "summary") {
		t.Errorf("stored annotations = %s, want no rendered text", stored)
	}
}

// A notification whose results never get recorded still ends: once it has
// had every attempt, the next claim makes it dead instead of delivering it.
func TestAlertOutbox_GivesUpWhenResultsAreNotRecorded(t *testing.T) {
	name := newAlertName("unrecorded")
	db := GetTestDB(t)

	var hits int

	var mu sync.Mutex

	hook := newPrivateAddressServer(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
	}))
	defer hook.Close()

	receiver := createReceiver(t, hook.URL, map[string]string{"alertname": name}, name)
	ingestAsService(t, alertJSON(newFingerprint(t), map[string]string{"alertname": name}))

	if _, err := db.Exec(`UPDATE api.alert_notifications SET attempts = $2 WHERE receiver_id = $1`,
		receiver, alert.MaxAttempts); err != nil {
		t.Fatalf("set attempts: %v", err)
	}

	d := alert.NewDispatcher(NewTestStorage(t), alert.Options{})
	if n, err := d.RunOnce(context.Background()); err != nil || n != 0 {
		t.Errorf("RunOnce = %d, %v; want nothing claimed", n, err)
	}

	var status, lastError string
	if err := db.QueryRow(`SELECT status, COALESCE(last_error, '') FROM api.alert_notifications WHERE receiver_id = $1`,
		receiver).Scan(&status, &lastError); err != nil {
		t.Fatalf("read notification: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if status != "dead" || !strings.Contains(lastError, "not recorded") || hits != 0 {
		t.Errorf("notification = %s (%q) after %d deliveries; want dead, undelivered", status, lastError, hits)
	}
}

// deliveryCounter is a webhook that answers 200 and counts requests per path.
type deliveryCounter struct {
	mu   sync.Mutex
	hits map[string]int
}

func (c *deliveryCounter) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.hits[r.URL.Path]++
}

func (c *deliveryCounter) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.hits[path]
}

// notificationOf returns the status and last_error of a receiver's only notification.
func notificationOf(t *testing.T, receiver int) (string, string) {
	t.Helper()

	var status, lastError string
	if err := GetTestDB(t).QueryRow(`SELECT status, COALESCE(last_error, '') FROM api.alert_notifications
		WHERE receiver_id = $1`, receiver).Scan(&status, &lastError); err != nil {
		t.Fatalf("read notification: %v", err)
	}

	return status, lastError
}

// A receiver row that neutree-core cannot decode, written past the trigger,
// makes only its own notification dead; the claim response, which holds the
// decrypted secrets, appears in no error.
func TestAlertOutbox_UndecodableReceiverOnlyFailsItself(t *testing.T) {
	name := newAlertName("undecodable")
	db := GetTestDB(t)
	hook := &deliveryCounter{hits: map[string]int{}}
	srv := newPrivateAddressServer(t, hook)
	defer srv.Close()

	good := createReceiver(t, srv.URL+"/good", map[string]string{"alertname": name}, name)
	bad := createReceiver(t, srv.URL+"/bad", map[string]string{"alertname": name}, name)

	if err := execWithContext(t, db, []SetContextFunc{func(tx *sql.Tx) error {
		_, err := tx.Exec(`SET LOCAL session_replication_role = replica`)
		return err
	}}, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE api.alert_receivers SET spec.webhook = (spec).webhook || '{"timeout_seconds": 10.5}'
			WHERE id = $1`, bad)
		return err
	}); err != nil {
		t.Fatalf("corrupt receiver: %v", err)
	}

	ingestAsService(t, alertJSON(newFingerprint(t), map[string]string{"alertname": name}))

	n, err := alert.NewDispatcher(NewTestStorage(t), alert.Options{}).RunOnce(context.Background())
	if err != nil && strings.Contains(err.Error(), "whsec_") {
		t.Fatalf("RunOnce error holds a webhook secret")
	}

	if err != nil || n != 2 {
		t.Fatalf("RunOnce = %d, %v; want 2 claimed", n, err)
	}

	if status, _ := notificationOf(t, good); status != "delivered" || hook.count("/good") != 1 {
		t.Errorf("good receiver notification = %s, %d deliveries; want delivered once", status, hook.count("/good"))
	}

	status, lastError := notificationOf(t, bad)
	if status != "dead" || hook.count("/bad") != 0 || lastError == "" || strings.Contains(lastError, "whsec_") {
		t.Errorf("bad receiver notification = %s (%q), %d deliveries; want dead with a reason and no secret",
			status, lastError, hook.count("/bad"))
	}
}

// A secret that no longer decrypts, as after the key changed, fails only that
// receiver's notifications, as failed attempts: once the secret is set again,
// the retry delivers.
func TestAlertOutbox_UndecryptableSecretOnlyFailsItsReceiver(t *testing.T) {
	name := newAlertName("undecryptable")
	db := GetTestDB(t)
	hook := &deliveryCounter{hits: map[string]int{}}
	srv := newPrivateAddressServer(t, hook)
	defer srv.Close()

	good := createReceiver(t, srv.URL+"/good", map[string]string{"alertname": name}, name)
	bad := createReceiver(t, srv.URL+"/bad", map[string]string{"alertname": name}, name)

	if _, err := db.Exec(`UPDATE api.alert_receiver_secrets
		SET webhook_secret = pgp_sym_encrypt('whsec_b3RoZXI=', 'another-key') WHERE receiver_id = $1`, bad); err != nil {
		t.Fatalf("re-encrypt secret: %v", err)
	}

	ingestAsService(t, alertJSON(newFingerprint(t), map[string]string{"alertname": name}))

	n, err := alert.NewDispatcher(NewTestStorage(t), alert.Options{}).RunOnce(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("RunOnce = %d, %v; want both claimed", n, err)
	}

	if status, _ := notificationOf(t, good); status != "delivered" || hook.count("/good") != 1 {
		t.Errorf("good receiver notification = %s, %d deliveries; want delivered once", status, hook.count("/good"))
	}

	status, lastError := notificationOf(t, bad)
	if status != "pending" || hook.count("/bad") != 0 || !strings.Contains(lastError, "decrypt") || strings.Contains(lastError, "whsec_") {
		t.Errorf("bad receiver notification = %s (%q), %d deliveries; want pending, saying the secret cannot be decrypted",
			status, lastError, hook.count("/bad"))
	}

	if err := execWithContext(t, db, []SetContextFunc{setJwtSecretContextTo(TestJWTSecret)}, func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE api.alert_receivers SET spec.webhook = (spec).webhook || jsonb_build_object('secret', $2::text)
			WHERE id = $1`, bad, testWebhookSecret)
		return err
	}); err != nil {
		t.Fatalf("set the secret again: %v", err)
	}

	if _, err := db.Exec(`UPDATE api.alert_notifications SET next_attempt_at = now() WHERE receiver_id = $1`, bad); err != nil {
		t.Fatalf("make due: %v", err)
	}

	if n, err := alert.NewDispatcher(NewTestStorage(t), alert.Options{}).RunOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("retry RunOnce = %d, %v; want 1 claimed", n, err)
	}

	if status, _ := notificationOf(t, bad); status != "delivered" || hook.count("/bad") != 1 {
		t.Errorf("after the secret is set again = %s, %d deliveries; want delivered once", status, hook.count("/bad"))
	}
}

type claimedRow struct {
	ID         int64  `json:"id"`
	AlertID    int64  `json:"alert_id"`
	Event      string `json:"event"`
	ReceiverID int    `json:"receiver_id"`
}

// claimFor claims due notifications through PostgREST and returns those of
// receivers as "receiver:event:alert" strings.
func claimFor(t *testing.T, svc interface {
	CallDatabaseFunction(string, map[string]interface{}, interface{}) error
}, receivers map[int]string, alerts map[int64]string) []string {
	t.Helper()

	var res struct {
		Notifications []claimedRow `json:"notifications"`
	}
	if err := svc.CallDatabaseFunction("claim_alert_notifications", map[string]interface{}{
		"p_limit": 1000, "p_lease_seconds": 300,
	}, &res); err != nil {
		t.Fatalf("claim: %v", err)
	}

	var got []string

	for _, r := range res.Notifications {
		if name, ok := receivers[r.ReceiverID]; ok {
			got = append(got, name+":"+r.Event+":"+alerts[r.AlertID])
		}
	}

	sort.Strings(got)

	return got
}

// A receiver gets the events of one fingerprint in order: a newer event waits
// while an older one is pending, in backoff or leased, and goes once the older
// one is delivered or dead. Other fingerprints and receivers go on meanwhile.
func TestAlertOutbox_DeliversAFingerprintsEventsInOrder(t *testing.T) {
	name := newAlertName("order")
	db := GetTestDB(t)
	svc := NewTestStorage(t)

	ra := createReceiver(t, "http://192.0.2.1/a", map[string]string{"alertname": name}, name)
	rb := createReceiver(t, "http://192.0.2.1/b", map[string]string{"alertname": name}, name)
	receivers := map[int]string{ra: "a", rb: "b"}

	fp, other := newFingerprint(t), newFingerprint(t)
	labels := map[string]string{"alertname": name}

	ingestAsService(t, alertJSON(fp, labels))
	first := latestAlert(t, fp).ID
	ingestAsService(t, resolveJSON(fp, labels))
	ingestAsService(t, alertJSON(fp, labels))
	second := latestAlert(t, fp).ID
	ingestAsService(t, alertJSON(other, map[string]string{"alertname": name, "x": "y"}))
	alerts := map[int64]string{first: "first", second: "second", latestAlert(t, other).ID: "other"}

	// a's first firing failed once and waits for its retry.
	if _, err := db.Exec(`UPDATE api.alert_notifications SET attempts = 1, next_attempt_at = now() + interval '1 hour'
		WHERE receiver_id = $1 AND alert_id = $2 AND event = 'firing'`, ra, first); err != nil {
		t.Fatalf("back off: %v", err)
	}

	want := []string{"a:firing:other", "b:firing:first", "b:firing:other"}
	if got := claimFor(t, svc, receivers, alerts); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("first claim = %v, want %v", got, want)
	}

	// a's firing gives up and b's is delivered: both resolves are next.
	if _, err := db.Exec(`UPDATE api.alert_notifications SET status = CASE WHEN receiver_id = $1 THEN 'dead' ELSE 'delivered' END
		WHERE alert_id IN ($2, $3) AND event = 'firing'`, ra, first, latestAlert(t, other).ID); err != nil {
		t.Fatalf("finish firing: %v", err)
	}

	want = []string{"a:resolved:first", "b:resolved:first"}
	if got := claimFor(t, svc, receivers, alerts); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("second claim = %v, want %v", got, want)
	}

	// a's resolve lease runs out unrecorded: it is claimed again, still ahead
	// of the next firing; b's resolve is still leased, so b gets nothing.
	if _, err := db.Exec(`UPDATE api.alert_notifications SET next_attempt_at = now() - interval '1 second'
		WHERE receiver_id = $1 AND event = 'resolved'`, ra); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	want = []string{"a:resolved:first"}
	if got := claimFor(t, svc, receivers, alerts); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("third claim = %v, want %v", got, want)
	}
}

// A receiver that hangs holds only a few delivery slots, and a notification
// for another receiver that arrives meanwhile is delivered without waiting.
func TestAlertOutbox_HungReceiverDoesNotDelayOthers(t *testing.T) {
	name := newAlertName("hung")
	db := GetTestDB(t)

	var (
		mu               sync.Mutex
		hanging, maxHung int
		fastAt           time.Time
	)

	release := make(chan struct{})
	srv := newPrivateAddressServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fast" {
			mu.Lock()
			fastAt = time.Now()
			mu.Unlock()

			return
		}

		mu.Lock()
		hanging++
		maxHung = max(maxHung, hanging)
		mu.Unlock()

		select {
		case <-release:
		case <-r.Context().Done():
		}

		mu.Lock()
		hanging--
		mu.Unlock()
	}))
	defer srv.Close()
	defer close(release)

	slow := createReceiver(t, srv.URL+"/slow", map[string]string{"alertname": name, "to": "slow"}, name)
	createReceiver(t, srv.URL+"/fast", map[string]string{"alertname": name, "to": "fast"}, name)

	if _, err := db.Exec(`UPDATE api.alert_receivers SET spec.webhook = (spec).webhook || '{"timeout_seconds": 30}'
		WHERE id = $1`, slow); err != nil {
		t.Fatalf("set timeout: %v", err)
	}

	for range 10 {
		ingestAsService(t, alertJSON(newFingerprint(t), map[string]string{"alertname": name, "to": "slow"}))
	}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})

	go func() {
		alert.NewDispatcher(NewTestStorage(t), alert.Options{}).Start(ctx)
		close(stopped)
	}()

	defer func() {
		cancel()
		<-stopped
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		h := hanging
		mu.Unlock()

		if h > 0 {
			break
		}

		if time.Now().After(deadline) {
			t.Fatal("the slow receiver got no request")
		}

		time.Sleep(50 * time.Millisecond)
	}

	sent := time.Now()
	ingestAsService(t, alertJSON(newFingerprint(t), map[string]string{"alertname": name, "to": "fast"}))

	for {
		mu.Lock()
		at := fastAt
		mu.Unlock()

		if !at.IsZero() {
			break
		}

		if time.Since(sent) > 15*time.Second {
			t.Fatal("the fast receiver waited for the hung one")
		}

		time.Sleep(50 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()

	if maxHung > 4 {
		t.Errorf("the hung receiver held %d slots at once, want at most 4", maxHung)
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
				now() - interval '500 days', now() - interval '400 days', now() - interval '400 days',
				CASE WHEN $3 = 'stale' THEN now() - interval '400 days' END,
				CASE WHEN $3 = 'resolved' THEN now() - $4::interval END, 'core:test')`,
			newFingerprint(t), name, state, resolvedAgo); err != nil {
			t.Fatalf("seed %s alert: %v", state, err)
		}
	}

	insert("resolved", "366 days")
	insert("resolved", "364 days")
	insert("stale", "0")
	insert("firing", "0")

	var deleted int
	if err := NewTestStorage(t).CallDatabaseFunction("cleanup_resolved_alerts",
		map[string]any{"p_older_than": "365 days", "p_batch_size": 1000}, &deleted); err != nil {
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

	// Every spec gets a valid locale unless the case sets its own.
	receiverIn := func(workspace, name string, spec map[string]any) string {
		if _, ok := spec["locale"]; !ok {
			spec["locale"] = i18n.Fallback
		}

		meta := map[string]any{"name": name}
		if workspace != "" {
			meta["workspace"] = workspace
		}

		return mustJSON(map[string]any{"api_version": "v1", "kind": "AlertReceiver", "metadata": meta, "spec": spec})
	}

	receiver := func(name string, spec map[string]any) string {
		return receiverIn("", name, spec)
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
		{"no locale", map[string]any{"type": "webhook", "webhook": webhook(nil), "locale": nil}, "10368"},
		{"empty locale", map[string]any{"type": "webhook", "webhook": webhook(nil), "locale": ""}, "10368"},
		{"malformed locale", map[string]any{"type": "webhook", "webhook": webhook(nil), "locale": "en_US"}, "10368"},
		{"no url", map[string]any{"type": "webhook", "webhook": map[string]any{}}, "10374"},
		{"bad url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "ftp://x"}}, "10375"},
		{"timeout too long", map[string]any{"type": "webhook", "webhook": webhook(map[string]any{"timeout_seconds": 61})}, "10376"},
		{"secret not a string", map[string]any{"type": "webhook", "webhook": webhook(map[string]any{"secret": 1})}, "10377"},
		{"secret without whsec_", map[string]any{"type": "webhook", "webhook": webhook(map[string]any{"secret": "s3cret"})}, "10377"},
		{"secret not base64", map[string]any{"type": "webhook", "webhook": webhook(map[string]any{"secret": "whsec_a*b"})}, "10377"},
		{"ca_cert not a string", map[string]any{"type": "webhook", "webhook": webhook(map[string]any{"ca_cert": 1})}, "10365"},
		{"ca_cert not PEM", map[string]any{"type": "webhook", "webhook": webhook(map[string]any{"ca_cert": "not a cert"})}, "10365"},
		{"insecure_skip_verify not a boolean", map[string]any{"type": "webhook",
			"webhook": webhook(map[string]any{"insecure_skip_verify": "yes"})}, "10366"},
		{"match_labels not strings", map[string]any{"type": "webhook", "webhook": webhook(nil),
			"match_labels": map[string]any{"a": 1}}, "10378"},
		{"loopback url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "http://127.0.0.1:8080/x"}}, "10363"},
		{"localhost url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "http://LOCALHOST./x"}}, "10363"},
		{"ipv6 loopback url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "http://[::1]:80/x"}}, "10363"},
		{"mapped loopback url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "http://[::ffff:127.0.0.1]/x"}}, "10363"},
		{"metadata url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "http://169.254.169.254/latest"}}, "10363"},
		{"userinfo before loopback", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "http://a:b@127.0.0.9/x"}}, "10363"},
		{"unspecified url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "http://0.0.0.0/x"}}, "10363"},
		{"multicast url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "http://224.0.0.1/x"}}, "10363"},
		{"ipv6 link-local url", map[string]any{"type": "webhook", "webhook": map[string]any{"url": "https://[fe80::1]/x"}}, "10363"},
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

	if code != http.StatusCreated || !strings.Contains(raw, `"enabled":true`) || !strings.Contains(raw, `"locale":"en-US"`) {
		t.Fatalf("valid receiver = HTTP %d %s, want 201 enabled by default with its locale", code, raw)
	}

	// The TLS options are not secret: reads return them.
	tlsName := newAlertName("tls")
	caPEM := "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"
	code, raw = postgrestAs(t, token, http.MethodPost, "/alert_receivers", receiver(tlsName, map[string]any{"type": "webhook",
		"webhook": webhook(map[string]any{"ca_cert": caPEM, "insecure_skip_verify": true})}))

	_, _ = GetTestDB(t).Exec(`DELETE FROM api.alert_receivers WHERE (metadata).name = $1`, tlsName)

	var created []struct {
		Spec struct {
			Webhook struct {
				CACert             string `json:"ca_cert"`
				InsecureSkipVerify bool   `json:"insecure_skip_verify"`
			} `json:"webhook"`
		} `json:"spec"`
	}

	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &created) != nil || len(created) != 1 ||
		created[0].Spec.Webhook.CACert != caPEM || !created[0].Spec.Webhook.InsecureSkipVerify {
		t.Errorf("receiver with TLS options = HTTP %d %s, want 201 returning ca_cert and insecure_skip_verify", code, raw)
	}

	// Private addresses are where on-premises receivers usually are.
	for _, url := range []string{"http://192.168.1.20:9000/hook", "http://10.0.0.1/x", "https://[fd00::1]/x", "http://127.example.com/x"} {
		privateName := newAlertName("private")
		code, raw := postgrestAs(t, token, http.MethodPost, "/alert_receivers",
			receiver(privateName, map[string]any{"type": "webhook", "webhook": map[string]any{"url": url}}))

		_, _ = GetTestDB(t).Exec(`DELETE FROM api.alert_receivers WHERE (metadata).name = $1`, privateName)

		if code != http.StatusCreated {
			t.Errorf("receiver at %s = HTTP %d %s, want 201", url, code, raw)
		}
	}

	if code, raw := postgrestAs(t, token, http.MethodPatch, "/alert_receivers?metadata->>name=eq."+name,
		mustJSON(map[string]any{"spec": map[string]any{"type": "webhook", "locale": i18n.Fallback,
			"webhook": map[string]any{"url": "http://localhost:9/x"}}})); code != http.StatusBadRequest ||
		!strings.Contains(raw, `"code":"10363"`) {
		t.Errorf("update to a loopback url = HTTP %d %s, want 400 with code 10363", code, raw)
	}

	if code, raw := postgrestAs(t, token, http.MethodPost, "/alert_receivers",
		receiverIn("default", newAlertName("ws"), map[string]any{"type": "webhook", "webhook": webhook(nil)})); code != http.StatusBadRequest ||
		!strings.Contains(raw, `"code":"10360"`) {
		t.Errorf("receiver with a workspace = HTTP %d %s, want 400 with code 10360", code, raw)
	}

	if code, raw := postgrestAs(t, token, http.MethodPost, "/alert_receivers",
		receiver(name, map[string]any{"type": "webhook", "webhook": webhook(nil)})); code != http.StatusConflict {
		t.Errorf("duplicate name = HTTP %d %s, want 409", code, raw)
	}

	if code, raw := postgrestAs(t, userTokenWithPermissions(t, "alert-recv-reader", []string{"alert_receiver:read"}),
		http.MethodGet, "/alert_receivers?metadata->>name=eq."+name, ""); code != http.StatusOK || !strings.Contains(raw, name) {
		t.Errorf("a global alert_receiver:read holder = HTTP %d %s, want the receiver", code, raw)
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

// The trigger keeps only the webhook settings neutree-core knows, with the
// types it decodes, so no stored receiver can fail a delivery batch.
func TestAlertReceiver_WebhookNormalized(t *testing.T) {
	token := adminToken(t)
	db := GetTestDB(t)
	name := newAlertName("normalized")

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.alert_receivers WHERE (metadata).name = $1`, name)
	})

	code, raw := postgrestAs(t, token, http.MethodPost, "/alert_receivers", `{"api_version": "v1", "kind": "AlertReceiver",
		"metadata": {"name": "`+name+`"}, "spec": {"type": "webhook", "locale": "`+i18n.Fallback+`", "webhook": {
		"url": "https://hooks.example.com/x", "URL": 1, "Timeout_Seconds": "x", "timeout_seconds": 10.0,
		"insecure_skip_verify": null, "ca_cert": "", "extra": {"a": 1}}}}`)
	if code != http.StatusCreated {
		t.Fatalf("create = HTTP %d %s, want 201", code, raw)
	}

	var stored string
	if err := db.QueryRow(`SELECT (spec).webhook::text FROM api.alert_receivers WHERE (metadata).name = $1`,
		name).Scan(&stored); err != nil {
		t.Fatalf("read spec: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(stored), &got); err != nil {
		t.Fatalf("decode %s: %v", stored, err)
	}

	want := map[string]any{"url": "https://hooks.example.com/x", "timeout_seconds": float64(10), "ca_cert": ""}
	if fmt.Sprint(got) != fmt.Sprint(want) || strings.Contains(stored, "10.0") {
		t.Errorf("stored webhook = %s, want %v", stored, want)
	}
}

// The webhook secret is stored encrypted, never returned over REST, kept by an
// update without one, and decrypted only for neutree-core's delivery.
func TestAlertReceiver_SecretEncrypted(t *testing.T) {
	token := adminToken(t)
	db := GetTestDB(t)
	name := newAlertName("secret")

	spec := func(url, secret string) map[string]any {
		hook := map[string]any{"url": url}
		if secret != "" {
			hook["secret"] = secret
		}

		return map[string]any{"type": "webhook", "locale": i18n.Fallback, "webhook": hook}
	}

	code, raw := postgrestAs(t, token, http.MethodPost, "/alert_receivers", mustJSON(map[string]any{
		"api_version": "v1", "kind": "AlertReceiver", "metadata": map[string]any{"name": name},
		"spec": spec("http://192.0.2.1/a", testWebhookSecret),
	}))

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.alert_receivers WHERE (metadata).name = $1`, name)
	})

	if code != http.StatusCreated || strings.Contains(raw, "whsec_") || strings.Contains(raw, `"secret"`) {
		t.Fatalf("create = HTTP %d %s, want 201 without the secret", code, raw)
	}

	var id int
	if err := db.QueryRow(`SELECT id FROM api.alert_receivers WHERE (metadata).name = $1`, name).Scan(&id); err != nil {
		t.Fatalf("read receiver: %v", err)
	}

	stored := func() (spec string, cipher []byte, plain string) {
		t.Helper()

		if err := db.QueryRow(`SELECT (spec).webhook::text FROM api.alert_receivers WHERE id = $1`, id).Scan(&spec); err != nil {
			t.Fatalf("read spec: %v", err)
		}

		if err := db.QueryRow(`SELECT webhook_secret, pgp_sym_decrypt(webhook_secret, $2)
			FROM api.alert_receiver_secrets WHERE receiver_id = $1`, id, TestJWTSecret).Scan(&cipher, &plain); err != nil {
			t.Fatalf("read secret: %v", err)
		}

		return spec, cipher, plain
	}

	specText, cipher, plain := stored()
	if strings.Contains(specText, "secret") || strings.Contains(string(cipher), testWebhookSecret) ||
		strings.Contains(string(cipher), strings.TrimPrefix(testWebhookSecret, "whsec_")) || plain != testWebhookSecret {
		t.Errorf("stored spec %s, secret decrypts to %q; want no secret in spec and an encrypted copy", specText, plain)
	}

	if code, raw := postgrestAs(t, token, http.MethodGet, "/alert_receivers?id=eq."+strconv.Itoa(id), ""); code != http.StatusOK ||
		strings.Contains(raw, "whsec_") {
		t.Errorf("read = HTTP %d %s, want no secret", code, raw)
	}

	if code, raw := postgrestAs(t, token, http.MethodGet, "/alert_receiver_secrets", ""); code < 400 {
		t.Errorf("reading the secrets table = HTTP %d %s, want a rejection", code, raw)
	}

	// An update without a secret keeps it; one with a secret replaces it.
	if code, raw := postgrestAs(t, token, http.MethodPatch, "/alert_receivers?id=eq."+strconv.Itoa(id),
		mustJSON(map[string]any{"spec": spec("http://192.0.2.1/b", "")})); code >= 300 {
		t.Fatalf("update without a secret = HTTP %d %s", code, raw)
	}

	if specText, _, plain := stored(); !strings.Contains(specText, "/b") || plain != testWebhookSecret {
		t.Errorf("after an update without a secret: spec %s, secret %q; want the new url and the old secret", specText, plain)
	}

	const newSecret = "whsec_bmV3LXNlY3JldC1rZXk="
	if code, raw := postgrestAs(t, token, http.MethodPatch, "/alert_receivers?id=eq."+strconv.Itoa(id),
		mustJSON(map[string]any{"spec": spec("http://192.0.2.1/b", newSecret)})); code >= 300 {
		t.Fatalf("update with a secret = HTTP %d %s", code, raw)
	}

	if _, _, plain := stored(); plain != newSecret {
		t.Errorf("after an update with a secret: %q, want %q", plain, newSecret)
	}

	// Without the key nothing is encrypted or decrypted.
	if _, err := db.Exec(`UPDATE api.alert_receivers SET spec.webhook = '{"url": "http://192.0.2.1/c", "secret": "`+newSecret+`"}'
		WHERE id = $1`, id); err == nil || !strings.Contains(err.Error(), "10364") {
		t.Errorf("write without app.settings.jwt_secret = %v, want code 10364", err)
	}

	if _, err := db.Exec(`DELETE FROM api.alert_receivers WHERE id = $1`, id); err != nil {
		t.Fatalf("delete receiver: %v", err)
	}

	var left int
	if err := db.QueryRow(`SELECT count(*) FROM api.alert_receiver_secrets WHERE receiver_id = $1`, id).Scan(&left); err != nil || left != 0 {
		t.Errorf("secret rows after delete = %d (%v), want 0", left, err)
	}
}

// An insert that names an existing receiver's id, or reuses its name, cannot
// touch that receiver's secret, whatever conflict resolution it asks for.
func TestAlertReceiver_InsertCannotReplaceAnotherSecret(t *testing.T) {
	db := GetTestDB(t)
	name := newAlertName("victim")
	victim := createReceiver(t, "http://192.0.2.1/v", map[string]string{"alertname": name}, name)

	var victimName string
	if err := db.QueryRow(`SELECT (metadata).name FROM api.alert_receivers WHERE id = $1`, victim).Scan(&victimName); err != nil {
		t.Fatalf("read receiver: %v", err)
	}

	user := rawUser(t, db, "recvcreator")
	bindGlobal(t, db, user, customRole(t, db, "alert_receiver:create", "alert_receiver:read"))
	token := tokenOf(t, user)

	const attackerSecret = "whsec_YXR0YWNrZXIta2V5"

	secret := func() string {
		t.Helper()

		var plain string
		if err := db.QueryRow(`SELECT pgp_sym_decrypt(webhook_secret, $2) FROM api.alert_receiver_secrets
			WHERE receiver_id = $1`, victim, TestJWTSecret).Scan(&plain); err != nil {
			t.Fatalf("read secret: %v", err)
		}

		return plain
	}

	body := func(id int, name string) string {
		row := map[string]any{
			"api_version": "v1", "kind": "AlertReceiver", "metadata": map[string]any{"name": name},
			"spec": map[string]any{"type": "webhook", "locale": i18n.Fallback,
				"webhook": map[string]any{"url": "http://192.0.2.1/a", "secret": attackerSecret}},
		}
		if id != 0 {
			row["id"] = id
		}

		return mustJSON(row)
	}

	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM api.alert_receivers WHERE (metadata).name LIKE 'attacker-%'`)
	})

	for _, tc := range []struct {
		name, body, prefer string
	}{
		{"same id, ignore duplicates", body(victim, newAlertName("attacker")), "resolution=ignore-duplicates"},
		{"same id, merge duplicates", body(victim, newAlertName("attacker")), "resolution=merge-duplicates"},
		{"same id", body(victim, newAlertName("attacker")), ""},
		{"same name, ignore duplicates", body(0, victimName), "resolution=ignore-duplicates"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, raw := postgrestPrefer(t, token, http.MethodPost, "/alert_receivers", tc.body, tc.prefer)
			if code < 400 {
				t.Errorf("insert = HTTP %d %s, want a rejection", code, raw)
			}

			if got := secret(); got != testWebhookSecret {
				t.Errorf("victim's secret was replaced")
			}
		})
	}
}

// postgrestPrefer is postgrestAs with extra Prefer preferences.
func postgrestPrefer(t *testing.T, token, method, path, body, prefer string) (int, string) {
	t.Helper()

	req, err := http.NewRequest(method, GetPostgRESTURL()+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Profile", "api")
	req.Header.Set("Content-Profile", "api")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Prefer", strings.Trim("return=representation,"+prefer, ","))

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)

	return resp.StatusCode, string(raw)
}

func TestAlertPermissions_GrantedToAdmin(t *testing.T) {
	var missing []string
	if err := GetTestDB(t).QueryRow(`
		SELECT COALESCE(array_agg(p::text), '{}') FROM unnest(ARRAY[
			'alert:read', 'alert_receiver:read', 'alert_receiver:create',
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

// A receiver that was down for long gets the current state, not every event
// in between: a due event over an hour old is dropped when a later one of the
// same alert waits, and the newest is kept however old.
func TestAlertOutbox_SupersedesOldEventsOfABacklog(t *testing.T) {
	name := newAlertName("backlog")
	db := GetTestDB(t)
	svc := NewTestStorage(t)

	ra := createReceiver(t, "http://192.0.2.1/a", map[string]string{"alertname": name}, name)
	receivers := map[int]string{ra: "a"}

	fp := newFingerprint(t)
	labels := map[string]string{"alertname": name}

	ingestAsService(t, alertJSON(fp, labels))
	first := latestAlert(t, fp).ID
	ingestAsService(t, resolveJSON(fp, labels))
	ingestAsService(t, alertJSON(fp, labels))
	second := latestAlert(t, fp).ID
	alerts := map[int64]string{first: "first", second: "second"}

	// Every event is two hours old; the first resolve is leased.
	if _, err := db.Exec(`UPDATE api.alert_notifications
		SET created_at = now() - interval '2 hours',
		    next_attempt_at = CASE WHEN event = 'resolved' THEN now() + interval '5 minutes' ELSE now() END
		WHERE receiver_id = $1`, ra); err != nil {
		t.Fatalf("age the backlog: %v", err)
	}

	// The first firing goes; the leased resolve stays and holds the newest back.
	var res struct {
		Dead []struct {
			ReceiverName string `json:"receiver_name"`
			Reason       string `json:"reason"`
			Count        int    `json:"count"`
		} `json:"dead"`
	}
	if err := svc.CallDatabaseFunction("claim_alert_notifications", map[string]interface{}{"p_limit": 1000}, &res); err != nil {
		t.Fatalf("claim: %v", err)
	}

	if len(res.Dead) != 1 || res.Dead[0].Count != 1 || !strings.Contains(res.Dead[0].Reason, "superseded") ||
		res.Dead[0].ReceiverName == "" {
		t.Fatalf("dead = %+v, want the first firing superseded, named by its receiver", res.Dead)
	}

	// Once the lease runs out, the old resolve is superseded too, and the newest goes.
	if _, err := db.Exec(`UPDATE api.alert_notifications SET next_attempt_at = now()
		WHERE receiver_id = $1 AND status = 'pending'`, ra); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	want := []string{"a:firing:second"}
	if got := claimFor(t, svc, receivers, alerts); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("claim = %v, want %v", got, want)
	}

	// The newest is never dropped by age.
	if _, err := db.Exec(`UPDATE api.alert_notifications SET next_attempt_at = now()
		WHERE receiver_id = $1 AND status = 'pending'`, ra); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	if got := claimFor(t, svc, receivers, alerts); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("claim again = %v, want %v", got, want)
	}
}

// A retry is due after a delay counted on the database's clock, and a release
// hands a claimed row back due now without counting the attempt.
func TestAlertOutbox_CompleteUsesTheDatabaseClock(t *testing.T) {
	name := newAlertName("complete")
	db := GetTestDB(t)
	svc := NewTestStorage(t)

	receiver := createReceiver(t, "http://192.0.2.1/a", map[string]string{"alertname": name}, name)
	ingestAsService(t, alertJSON(newFingerprint(t), map[string]string{"alertname": name}))

	var id int64
	if err := db.QueryRow(`UPDATE api.alert_notifications SET attempts = 1, next_attempt_at = now() + interval '5 minutes'
		WHERE receiver_id = $1 RETURNING id`, receiver).Scan(&id); err != nil {
		t.Fatalf("lease: %v", err)
	}

	var recorded bool
	if err := svc.CallDatabaseFunction("complete_alert_notification", map[string]any{
		"p_id": id, "p_status": "pending", "p_error": "HTTP 503", "p_retry_after_seconds": 40,
	}, &recorded); err != nil || !recorded {
		t.Fatalf("complete pending = %t, %v", recorded, err)
	}

	var delay float64
	if err := db.QueryRow(`SELECT extract(epoch FROM next_attempt_at - now()) FROM api.alert_notifications WHERE id = $1`,
		id).Scan(&delay); err != nil {
		t.Fatalf("read retry time: %v", err)
	}

	if delay < 35 || delay > 41 {
		t.Errorf("retry due in %.1fs, want about 40s from the database's now", delay)
	}

	if _, err := db.Exec(`UPDATE api.alert_notifications SET attempts = 2, next_attempt_at = now() + interval '5 minutes'
		WHERE id = $1`, id); err != nil {
		t.Fatalf("lease again: %v", err)
	}

	if err := svc.CallDatabaseFunction("complete_alert_notification", map[string]any{
		"p_id": id, "p_status": "released",
	}, &recorded); err != nil || !recorded {
		t.Fatalf("release = %t, %v", recorded, err)
	}

	var (
		status, lastError string
		attempts          int
		due               bool
	)
	if err := db.QueryRow(`SELECT status, COALESCE(last_error, ''), attempts, next_attempt_at <= now()
		FROM api.alert_notifications WHERE id = $1`, id).Scan(&status, &lastError, &attempts, &due); err != nil {
		t.Fatalf("read notification: %v", err)
	}

	if status != "pending" || attempts != 1 || !due || lastError != "HTTP 503" {
		t.Errorf("released = %s after %d attempts, due %t, error %q; want pending, due, 1 attempt, error kept",
			status, attempts, due, lastError)
	}
}
