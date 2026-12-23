package alert

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
