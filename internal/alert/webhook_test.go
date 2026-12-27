package alert

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/i18n"
)

const testSecret = "whsec_dGVzdC1zZWNyZXQta2V5LTAxMjM0NTY3ODk="

func TestSign(t *testing.T) {
	// The test vector of the Standard Webhooks reference libraries.
	got, err := Sign("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw", "msg_p5jXN8AQM9LWM0D4loKWxJek", 1614265330,
		[]byte(`{"test": 2432232314}`))
	require.NoError(t, err)
	assert.Equal(t, "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=", got)

	for _, bad := range []string{"topsecret", "whsec_", "whsec_not base64!"} {
		_, err := Sign(bad, "1", 1, nil)
		assert.Error(t, err, bad)
	}
}

func TestClassify(t *testing.T) {
	cases := map[int]Outcome{
		200: Delivered, 202: Delivered, 204: Delivered,
		301: Dead, 400: Dead, 401: Dead, 404: Dead, 410: Dead,
		408: Retry, 429: Retry, 500: Retry, 502: Retry, 503: Retry,
	}

	for code, want := range cases {
		assert.Equal(t, want, Classify(code), "HTTP %d", code)
	}

}

func TestRetryDelay(t *testing.T) {
	want := []time.Duration{
		10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second,
		320 * time.Second, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute, 10 * time.Minute,
	}

	var total time.Duration

	for i, d := range want {
		assert.Equal(t, d, RetryDelay(i+1), "after attempt %d", i+1)
		total += d
	}

	// Waits between the 12 attempts add up to about an hour.
	assert.Equal(t, 60*time.Minute+30*time.Second, total)
}

// The timestamps come from to_jsonb(timestamptz).
const pgPayload = `{
	"fingerprint": "0123456789abcdef",
	"state": "firing",
	"labels": {"alertname": "EndpointUnavailable", "workspace": "default"},
	"annotations": {"summary": "down"},
	"starts_at": "2026-12-14T08:00:00.123456+00:00",
	"ends_at": "2026-12-14T08:05:00+00:00",
	"stale_at": null,
	"resolved_at": null,
	"generator_url": "http://vmalert/x"
}`

// loopbackPolicy lets webhooks reach the httptest servers, which listen on loopback.
func loopbackPolicy() *AddressPolicy {
	return &AddressPolicy{Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}
}

func loopbackClient() *http.Client {
	return newWebhookClient(loopbackPolicy(), nil)
}

func testNotification(t *testing.T, event string) *Notification {
	t.Helper()

	n := &Notification{ID: 42, Event: event, Attempts: 1, ReceiverName: "ops"}
	require.NoError(t, json.Unmarshal([]byte(pgPayload), &n.Payload))

	return n
}

func TestBuildMessage(t *testing.T) {
	firing := BuildMessage(testNotification(t, EventFiring), "")
	assert.Equal(t, "4", firing.Version)
	assert.Equal(t, "firing", firing.Status)
	assert.Equal(t, "firing", firing.State)
	assert.Equal(t, "ops", firing.Receiver)
	assert.Equal(t, i18n.Fallback, firing.Locale, "no locale renders in the fallback")
	assert.Equal(t, "0123456789abcdef", firing.GroupKey)
	require.Len(t, firing.Alerts, 1)
	assert.True(t, firing.Alerts[0].EndsAt.IsZero(), "an open alert has a zero endsAt, as in Alertmanager")
	assert.Equal(t, time.Date(2026, 12, 14, 8, 0, 0, 123456000, time.UTC), firing.Alerts[0].StartsAt.UTC())
	assert.Equal(t, map[string]string{"summary": "down"}, firing.Alerts[0].Annotations)
	assert.Equal(t, "http://vmalert/x", firing.Alerts[0].GeneratorURL)

	stale := BuildMessage(testNotification(t, EventStale), "")
	assert.Equal(t, "firing", stale.Status, "a stale alert is still open")
	assert.Equal(t, EventStale, stale.State)
	assert.Equal(t, EventStale, stale.Alerts[0].State)
	assert.Contains(t, stale.Alerts[0].Annotations[StaleAnnotation], "2026-12-14T08:05:00Z")
	assert.Equal(t, "down", stale.CommonAnnotations["summary"])

	n := testNotification(t, EventResolved)
	resolved := BuildMessage(n, "")
	assert.Equal(t, "resolved", resolved.Status)
	assert.Equal(t, n.Payload.EndsAt, resolved.Alerts[0].EndsAt)
	assert.NotContains(t, resolved.Alerts[0].Annotations, StaleAnnotation)
	assert.NotContains(t, n.Payload.Annotations, StaleAnnotation, "the payload is not modified")

	body, err := json.Marshal(firing)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"endsAt":"0001-01-01T00:00:00Z"`)
	assert.Contains(t, string(body), `"truncatedAlerts":0`)
}

func TestBuildMessageRendersReasonText(t *testing.T) {
	n := testNotification(t, EventFiring)
	n.Payload.Labels = map[string]string{"alertname": "EndpointUnavailable", "workspace": "default", "endpoint": "qwen"}
	n.Payload.Annotations = map[string]string{"reason": "probe_failed", "failures": "3", "last_error": "HTTP 503: busy"}

	msg := BuildMessage(n, "")
	assert.Equal(t, "Endpoint default/qwen is unavailable", msg.Alerts[0].Annotations["summary"])
	assert.Equal(t, "3 consecutive inference requests through the gateway failed. Last error: HTTP 503: busy",
		msg.Alerts[0].Annotations["description"])
	assert.Equal(t, "probe_failed", msg.Alerts[0].Annotations["reason"], "structured fields are kept")
	assert.NotContains(t, n.Payload.Annotations, "summary", "the text is not written back")

	n = testNotification(t, EventResolved)
	n.Payload.Labels = map[string]string{"alertname": "GatewayUnreachable"}
	n.Payload.Annotations = map[string]string{"reason": "gateway_unreachable"}

	msg = BuildMessage(n, "")
	assert.Equal(t, "The inference gateway is unreachable", msg.Alerts[0].Annotations["summary"])
	assert.NotContains(t, msg.Alerts[0].Annotations, "description", "a resolved alert has no failures to describe")

	n = testNotification(t, EventFiring)
	n.Payload.Annotations = map[string]string{"reason": "unknown"}
	assert.Equal(t, map[string]string{"reason": "unknown"}, BuildMessage(n, "").Alerts[0].Annotations)
}

func TestBuildMessageLocale(t *testing.T) {
	require.NoError(t, i18n.Register(fstest.MapFS{"xx-TEST.json": {Data: []byte(`{
		"nativeName": "Test",
		"alert": {
			"reason": {
				"probe_failed": {"summary": "T {{workspace}} {{endpoint}}", "description": "T {{failures}} {{last_error}}"},
				"gateway_unreachable": {"summary": "T", "description": "T {{failures}} {{last_error}}"}
			},
			"stale": "T {{ends_at}}"
		}
	}`)}}))

	n := testNotification(t, EventStale)
	n.Locale = "xx-TEST"
	n.Payload.Labels = map[string]string{"workspace": "default", "endpoint": "qwen"}
	n.Payload.Annotations = map[string]string{"reason": "probe_failed", "failures": "3", "last_error": "busy"}

	msg := BuildMessage(n, "")
	assert.Equal(t, "xx-TEST", msg.Locale)
	assert.Equal(t, "T default qwen", msg.Alerts[0].Annotations["summary"])
	assert.Equal(t, "T 3 busy", msg.Alerts[0].Annotations["description"])
	assert.Equal(t, "T 2026-12-14T08:05:00Z", msg.Alerts[0].Annotations[StaleAnnotation])

	// A locale that is no longer available renders in the fallback.
	n.Locale = "yy-GONE"
	msg = BuildMessage(n, "")
	assert.Equal(t, i18n.Fallback, msg.Locale)
	assert.Equal(t, "Endpoint default/qwen is unavailable", msg.Alerts[0].Annotations["summary"])

	body, err := json.Marshal(msg)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"state":"stale","locale":"en-US"`)
}

type receivedRequest struct {
	header http.Header
	body   []byte
}

func TestDeliver(t *testing.T) {
	var got receivedRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.header = r.Header.Clone()
		got.body, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()

	now := time.Unix(1700000000, 0)
	n := testNotification(t, EventStale)
	n.Webhook = &v1.AlertReceiverWebhookSpec{URL: srv.URL, Secret: testSecret}

	outcome, err := Deliver(context.Background(), loopbackClient(), n, "", now)
	require.NoError(t, err)
	assert.Equal(t, Delivered, outcome)

	assert.Equal(t, "application/json", got.header.Get("Content-Type"))
	assert.Equal(t, "alert-webhook", got.header.Get("User-Agent"))
	assert.Equal(t, "42", got.header.Get(HeaderWebhookID))
	assert.Equal(t, "1700000000", got.header.Get(HeaderWebhookTimestamp))

	want, err := Sign(testSecret, "42", now.Unix(), got.body)
	require.NoError(t, err)
	assert.Equal(t, want, got.header.Get(HeaderWebhookSignature))

	for name := range got.header {
		assert.NotContains(t, strings.ToLower(name), "neutree", "header %s", name)
	}

	var msg WebhookMessage
	require.NoError(t, json.Unmarshal(got.body, &msg))
	assert.Equal(t, "ops", msg.Receiver)

	// No secret: unsigned.
	n.Webhook.Secret = ""
	_, err = Deliver(context.Background(), loopbackClient(), n, "", now)
	require.NoError(t, err)
	assert.Empty(t, got.header.Get(HeaderWebhookSignature))
	assert.Equal(t, "42", got.header.Get(HeaderWebhookID))

	// A malformed secret cannot sign, and retrying will not fix it.
	n.Webhook.Secret = "topsecret"
	outcome, err = Deliver(context.Background(), loopbackClient(), n, "", now)
	assert.Equal(t, Dead, outcome)
	assert.Error(t, err)
}

func TestDeliverFailures(t *testing.T) {
	status := http.StatusServiceUnavailable

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status == http.StatusFound {
			http.Redirect(w, r, "/elsewhere", status)
			return
		}

		w.WriteHeader(status)
		_, _ = w.Write([]byte("try later"))
	}))
	defer srv.Close()

	n := testNotification(t, EventFiring)
	n.Webhook = &v1.AlertReceiverWebhookSpec{URL: srv.URL}

	outcome, err := Deliver(context.Background(), loopbackClient(), n, "", time.Now())
	assert.Equal(t, Retry, outcome)
	assert.ErrorContains(t, err, "HTTP 503: try later")

	status = http.StatusFound
	outcome, err = Deliver(context.Background(), loopbackClient(), n, "", time.Now())
	assert.Equal(t, Dead, outcome, "redirects are not followed")
	assert.ErrorContains(t, err, "HTTP 302")

	n.Webhook = &v1.AlertReceiverWebhookSpec{URL: "http://127.0.0.1:1"}
	outcome, err = Deliver(context.Background(), loopbackClient(), n, "", time.Now())
	assert.Equal(t, Retry, outcome)
	assert.Error(t, err)

	n.Webhook = nil
	outcome, _ = Deliver(context.Background(), loopbackClient(), n, "", time.Now())
	assert.Equal(t, Dead, outcome)
}

// PostgreSQL rejects NUL in text and jsonb, so a receiver's answer must not
// carry it into last_error.
func TestDeliverErrorIsSafeText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("bad\x00body\xff\r\nend"))
	}))
	defer srv.Close()

	n := testNotification(t, EventFiring)
	n.Webhook = &v1.AlertReceiverWebhookSpec{URL: srv.URL}

	outcome, err := Deliver(context.Background(), loopbackClient(), n, "", time.Now())
	assert.Equal(t, Retry, outcome)
	require.Error(t, err)
	assert.Equal(t, "receiver answered HTTP 500: bad body\uFFFD  end", err.Error())
}

func TestSanitizeText(t *testing.T) {
	assert.Equal(t, "a b\uFFFDc d e", SanitizeText("a\x00b\xffc\td\x1be"))
	assert.Equal(t, "中文 ok", SanitizeText("中文 ok"))
}

func TestDispatcherRunOnce(t *testing.T) {
	codes := map[string]int{"/ok": 200, "/busy": 503, "/gone": 404}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(codes[r.URL.Path])
	}))
	defer srv.Close()

	claimed := []map[string]interface{}{
		{"id": 1, "event": "firing", "attempts": 1, "receiver_name": "a", "webhook": map[string]string{"url": srv.URL + "/ok"}},
		{"id": 2, "event": "firing", "attempts": 3, "receiver_name": "b", "webhook": map[string]string{"url": srv.URL + "/busy"}},
		{"id": 3, "event": "firing", "attempts": MaxAttempts, "receiver_name": "c", "webhook": map[string]string{"url": srv.URL + "/busy"}},
		{"id": 4, "event": "resolved", "attempts": 1, "receiver_name": "d", "webhook": map[string]string{"url": srv.URL + "/gone"}},
	}
	for _, c := range claimed {
		c["payload"] = json.RawMessage(pgPayload)
	}

	claimBody, err := json.Marshal(map[string]interface{}{"notifications": claimed})
	require.NoError(t, err)

	results := map[int64]map[string]interface{}{}

	rpc := &lockedRPC{fn: func(name string, params map[string]interface{}) (string, error) {
		switch name {
		case "claim_alert_notifications":
			assert.Equal(t, dispatchWorkers, params["p_limit"])
			assert.Equal(t, 300, params["p_lease_seconds"])
			assert.Equal(t, MaxAttempts, params["p_max_attempts"])

			return string(claimBody), nil
		case "complete_alert_notification":
			results[params["p_id"].(int64)] = params

			return "true", nil
		}

		return "", errors.New("unexpected rpc " + name)
	}}

	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	d := &Dispatcher{rpc: rpc, clients: NewWebhookClients(loopbackPolicy()), now: func() time.Time { return now }}

	n, err := d.RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 4, n)
	require.Len(t, results, 4)

	assert.Equal(t, "delivered", results[1]["p_status"])
	assert.NotContains(t, results[1], "p_error")

	assert.Equal(t, "pending", results[2]["p_status"])
	assert.Equal(t, 40, results[2]["p_retry_after_seconds"], "the database's clock decides when the retry is due")
	assert.NotContains(t, results[2], "p_next_attempt_at")
	assert.Contains(t, results[2]["p_error"], "HTTP 503")

	assert.Equal(t, "dead", results[3]["p_status"])
	assert.Contains(t, results[3]["p_error"], "gave up after "+strconv.Itoa(MaxAttempts)+" attempts")

	assert.Equal(t, "dead", results[4]["p_status"])
	assert.True(t, strings.Contains(results[4]["p_error"].(string), "HTTP 404"))
}

func TestDispatcherClaimError(t *testing.T) {
	rpc := &lockedRPC{fn: func(string, map[string]interface{}) (string, error) {
		return `{"code":"42501","message":"permission denied"}`, nil
	}}

	d := NewDispatcher(rpc, Options{})
	_, err := d.RunOnce(context.Background())
	assert.Error(t, err, "an error body must not read as an empty batch")
}

// The RPC client hands back PostgREST's error body as the result.
func TestDispatcherReportsUnrecordedResult(t *testing.T) {
	body := `{"code":"42501","message":"permission denied"}`
	d := NewDispatcher(&lockedRPC{fn: func(string, map[string]interface{}) (string, error) { return body, nil }}, Options{})
	n := testNotification(t, EventFiring)

	assert.Error(t, d.deliver(context.Background(), n), "an error body must not read as a recorded result")

	body = "false"
	assert.NoError(t, d.deliver(context.Background(), n), "a lost lease is not an error")
}

type lockedRPC struct {
	mu sync.Mutex
	fn func(name string, params map[string]interface{}) (string, error)
}

func (l *lockedRPC) CallDatabaseFunction(name string, params map[string]interface{}, result interface{}) error {
	l.mu.Lock()
	raw, err := l.fn(name, params)
	l.mu.Unlock()

	if err != nil {
		return err
	}

	if result == nil {
		return nil
	}

	return json.Unmarshal([]byte(raw), result)
}

// A built-in rule's alert links to its detail in the console; a sender's own
// link is kept, and without a console URL both links stay empty.
func TestBuildMessageLinks(t *testing.T) {
	n := testNotification(t, EventFiring)
	n.AlertID = 7
	n.Payload.GeneratorURL = ""
	n.Payload.Source = SourcePrefix + "endpoint-unavailable"

	msg := BuildMessage(n, "http://console.example:4174")
	assert.Equal(t, "http://console.example:4174", msg.ExternalURL)
	assert.Equal(t, "http://console.example:4174/default/alerts?alert=7", msg.Alerts[0].GeneratorURL)

	delete(n.Payload.Labels, LabelWorkspace)
	assert.Equal(t, "http://c/_all_/alerts?alert=7", BuildMessage(n, "http://c").Alerts[0].GeneratorURL,
		"a global alert is listed under every workspace")

	empty := BuildMessage(n, "")
	assert.Empty(t, empty.ExternalURL)
	assert.Empty(t, empty.Alerts[0].GeneratorURL)

	n.Payload.GeneratorURL = "http://vmalert/x"
	assert.Equal(t, "http://vmalert/x", BuildMessage(n, "http://c").Alerts[0].GeneratorURL)

	n.Payload.GeneratorURL = ""
	n.Payload.Source = "other"
	assert.Empty(t, BuildMessage(n, "http://c").Alerts[0].GeneratorURL, "only built-in rules get a link")
}
