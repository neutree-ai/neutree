package rules

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/neutree-ai/neutree/internal/alert"
)

// The fields these rules report must fill every placeholder of the catalog text.
func TestWebhookText(t *testing.T) {
	const stale = "No update was received before 2026-12-14T08:05:00Z. The source may have stopped reporting, so the current state is unknown."

	failing := &probeState{endpointRef: endpointRef{workspace: "default", name: "qwen"}, failures: 3, lastErr: "HTTP 503: busy"}
	recovered := &probeState{endpointRef: failing.endpointRef}

	endpoint := map[string]string{
		"reason": "probe_failed", "failures": "3", "last_error": "HTTP 503: busy",
		"summary":     "Endpoint default/qwen is unavailable",
		"description": "3 consecutive inference requests through the gateway failed. Last error: HTTP 503: busy",
	}
	gateway := map[string]string{
		"reason": "gateway_unreachable", "failures": "3", "last_error": "HTTP 503: busy",
		"summary": "The inference gateway is unreachable",
		"description": "3 consecutive gateway checks failed. Endpoint probes are paused until the gateway answers again. " +
			"Last error: HTTP 503: busy",
	}

	render := func(event string, labels, annotations map[string]string) map[string]string {
		return alert.BuildMessage(&alert.Notification{Event: event, Payload: alert.NotificationAlert{
			Labels: labels, Annotations: annotations, EndsAt: time.Date(2026, 12, 14, 8, 5, 0, 0, time.UTC),
		}}, "").Alerts[0].Annotations
	}

	for _, tc := range []struct {
		name string
		of   func(*probeState) (labels, annotations map[string]string)
		want map[string]string
	}{
		{"endpoint", func(s *probeState) (map[string]string, map[string]string) {
			a := endpointUnavailableAlert(s)
			return a.Labels, a.Annotations
		}, endpoint},
		{"gateway", func(s *probeState) (map[string]string, map[string]string) {
			a := gatewayUnreachableAlert(s)
			return a.Labels, a.Annotations
		}, gateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			labels, annotations := tc.of(failing)
			assert.Equal(t, tc.want, render(alert.EventFiring, labels, annotations))

			got := render(alert.EventStale, labels, annotations)
			assert.Equal(t, stale, got[alert.StaleAnnotation])
			delete(got, alert.StaleAnnotation)
			assert.Equal(t, tc.want, got)

			labels, annotations = tc.of(recovered)
			assert.Equal(t, map[string]string{"reason": tc.want["reason"], "summary": tc.want["summary"]},
				render(alert.EventResolved, labels, annotations))
		})
	}
}
