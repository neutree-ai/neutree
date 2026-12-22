package proxies

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func alertReceiverBody(t *testing.T, webhook map[string]any) string {
	t.Helper()

	return alertReceiverBodyIn(t, "en-US", webhook)
}

func alertReceiverBodyIn(t *testing.T, locale string, webhook map[string]any) string {
	t.Helper()

	spec := map[string]any{"type": "webhook", "webhook": webhook}
	if locale != "" {
		spec["locale"] = locale
	}

	b, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"name": "ops"},
		"spec":     spec,
	})
	require.NoError(t, err)

	return string(b)
}

func TestAlertReceiverValidation(t *testing.T) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))

	const (
		caMessage     = `"code":"10365","message":"spec.webhook.ca_cert must hold PEM certificates"`
		localeMessage = `"code":"10367","message":"spec.locale must be one of the available locales"`
	)

	tests := []struct {
		name     string
		method   string
		body     string
		wantHint string
	}{
		{"no locale is left for the database", http.MethodPost, alertReceiverBodyIn(t, "", map[string]any{"url": "https://h"}), ""},
		{"unknown locale", http.MethodPost, alertReceiverBodyIn(t, "xx-NONE", map[string]any{"url": "https://h"}), localeMessage},
		{"malformed locale on patch", http.MethodPatch, alertReceiverBodyIn(t, "not a tag", map[string]any{"url": "https://h"}), localeMessage},
		{"valid CA", http.MethodPost, alertReceiverBody(t, map[string]any{"url": "https://h", "ca_cert": ca}), ""},
		{"empty CA", http.MethodPost, alertReceiverBody(t, map[string]any{"url": "https://h", "ca_cert": ""}), ""},
		{"skip verify only", http.MethodPost, alertReceiverBody(t, map[string]any{"url": "https://h", "insecure_skip_verify": true}), ""},
		{"status-only patch", http.MethodPatch, `{"status":{"phase":"Ready"}}`, ""},
		{"not PEM", http.MethodPost, alertReceiverBody(t, map[string]any{"url": "https://h", "ca_cert": "not a cert"}),
			caMessage + `,"hint":"spec.webhook.ca_cert holds no PEM certificate`},
		{"bad certificate on patch", http.MethodPatch,
			alertReceiverBody(t, map[string]any{"url": "https://h", "ca_cert": "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"}),
			caMessage + `,"hint":"spec.webhook.ca_cert holds an invalid certificate`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var called atomic.Bool

			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called.Store(true)
				_, _ = io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusCreated)
			}))
			defer upstream.Close()

			gin.SetMode(gin.TestMode)

			router := gin.New()
			RegisterAlertReceiverRoutes(router.Group("/api/v1"), nil, &Dependencies{StorageAccessURL: upstream.URL})

			req := httptest.NewRequest(tt.method, "/api/v1/alert_receivers?id=eq.1", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")

			rec := newCloseNotifyRecorder()
			router.ServeHTTP(rec, req)

			if tt.wantHint == "" {
				assert.True(t, called.Load(), "a valid write reaches PostgREST: %s", rec.ResponseRecorder.Body.String())
				return
			}

			assert.Equal(t, http.StatusBadRequest, rec.ResponseRecorder.Code)
			assert.Contains(t, rec.ResponseRecorder.Body.String(), tt.wantHint)
			assert.False(t, called.Load(), "an invalid receiver must not reach PostgREST")
		})
	}
}
