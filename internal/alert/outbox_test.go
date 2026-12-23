package alert

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/pkg/storage"
)

const leakedSecret = "whsec_c2VjcmV0LWluLXRoZS1jbGFpbQ=="

// The claim response holds decrypted webhook secrets, so no error quotes it,
// whatever the storage client makes of it.
func TestDispatcherClaimErrorsHoldNoResponse(t *testing.T) {
	for name, body := range map[string]string{
		"truncated": `[{"id": 1, "webhook": {"url": "http://x", "secret": "` + leakedSecret,
		"not json":  `<html>` + leakedSecret + `</html>`,
		"object":    `{"id": 1, "webhook": {"secret": "` + leakedSecret + `"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			s, err := storage.New(storage.Options{AccessURL: srv.URL, Scheme: "api", JwtSecret: strings.Repeat("k", 32)})
			require.NoError(t, err)

			_, err = NewDispatcher(s, Options{}).RunOnce(context.Background())
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "c2VjcmV0")
		})
	}
}

// A row that does not decode is made dead on its own; the rest of the batch
// is delivered.
func TestDispatcherUndecodableRowOnlyFailsItself(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	claimBody := `[
		{"id": 1, "event": "firing", "attempts": 1, "receiver_name": "a", "payload": ` + pgPayload + `,
		 "webhook": {"url": "` + srv.URL + `"}},
		{"id": 2, "event": "firing", "attempts": 1, "receiver_name": "b", "payload": ` + pgPayload + `,
		 "webhook": {"url": "` + srv.URL + `", "secret": "` + leakedSecret + `", "timeout_seconds": 10.5}}
	]`

	results := map[int64]map[string]interface{}{}

	rpc := &lockedRPC{fn: func(name string, params map[string]interface{}) (string, error) {
		if name == "claim_alert_notifications" {
			return claimBody, nil
		}

		results[params["p_id"].(int64)] = params

		return "true", nil
	}}

	d := &Dispatcher{rpc: rpc, clients: NewWebhookClients(loopbackPolicy()), now: time.Now}

	n, err := d.RunOnce(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 2, n)

	assert.Equal(t, "delivered", results[1]["p_status"])
	assert.Equal(t, "dead", results[2]["p_status"])

	msg, _ := results[2]["p_error"].(string)
	assert.Contains(t, msg, "webhook.timeout_seconds")
	assert.NotContains(t, msg, "c2VjcmV0")

	raw, err := json.Marshal(results[2])
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "c2VjcmV0")
}

// While one receiver hangs, the dispatcher keeps claiming for the free slots
// and tells the claim what each receiver already holds; it stops when ctx ends.
func TestDispatcherClaimsForFreeSlots(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	hung := func(id int) string {
		return `{"id": ` + strconv.Itoa(id) + `, "event": "firing", "attempts": 1, "receiver_id": 7, "receiver_name": "h",
			"payload": ` + pgPayload + `, "webhook": {"url": "` + srv.URL + `"}}`
	}

	var (
		mu     sync.Mutex
		claims []map[string]interface{}
	)

	rpc := &lockedRPC{fn: func(name string, params map[string]interface{}) (string, error) {
		if name != "claim_alert_notifications" {
			return "true", nil
		}

		mu.Lock()
		defer mu.Unlock()

		claims = append(claims, params)
		if len(claims) == 1 {
			return "[" + hung(1) + "," + hung(2) + "," + hung(3) + "]", nil
		}

		return "[]", nil
	}}

	d := &Dispatcher{rpc: rpc, clients: NewWebhookClients(loopbackPolicy()), now: time.Now, interval: 10 * time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})

	go func() {
		d.Start(ctx)
		close(stopped)
	}()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()

		return len(claims) >= 3
	}, 2*time.Second, 5*time.Millisecond)

	mu.Lock()
	first, later := claims[0], claims[2]
	mu.Unlock()

	assert.Equal(t, dispatchWorkers, first["p_limit"])
	assert.Equal(t, receiverSlots, first["p_receiver_limit"])
	assert.Equal(t, dispatchWorkers-3, later["p_limit"], "only the free slots are claimed")
	assert.Equal(t, map[string]int{"7": 3}, later["p_busy"], "the claim knows what receiver 7 already holds")

	cancel()

	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the dispatcher did not stop when ctx ended")
	}
}
