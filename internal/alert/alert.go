// Package alert holds what the notification outbox and the alert rules share:
// the alert type, fingerprints, webhook delivery and the database calls that
// record alerts.
package alert

import (
	"time"

	"github.com/pkg/errors"
	"github.com/prometheus/common/model"

	"github.com/neutree-ai/neutree/internal/cron"
)

const (
	LabelAlertName = "alertname"
	// LabelWorkspace scopes an alert to a workspace; without it the alert is global.
	LabelWorkspace = "workspace"
	LabelEndpoint  = "endpoint"

	// AnnotationReason selects the text the UI and the webhook render. Built-in
	// rules store no display text, only the reason and the values it uses.
	AnnotationReason = "reason"

	ingestRPC = "ingest_alerts"
)

// Alert is what a rule reports. A zero EndsAt means firing until the default
// lease runs out; one that is not in the future resolves the alert.
type Alert struct {
	Labels      map[string]string
	Annotations map[string]string
	EndsAt      time.Time
}

// ingestItem is one item of the ingest_alerts RPC.
type ingestItem struct {
	Fingerprint string            `json:"fingerprint"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations,omitempty"`
	EndsAt      *time.Time        `json:"ends_at,omitempty"`
}

// Fingerprint identifies an alert by its labels, exactly as Prometheus and
// Alertmanager do.
func Fingerprint(labels map[string]string) string {
	set := make(model.LabelSet, len(labels))
	for name, value := range labels {
		set[model.LabelName(name)] = model.LabelValue(value)
	}

	return set.Fingerprint().String()
}

// Ingest validates alerts and records them as neutree-core, tagging them with source.
func Ingest(rpc cron.RPCCaller, alerts []Alert, source string) error {
	if len(alerts) == 0 {
		return nil
	}

	items := make([]ingestItem, 0, len(alerts))

	for i := range alerts {
		a := &alerts[i]

		if a.Labels[LabelAlertName] == "" {
			return errors.Errorf("alert %d: label %q is required", i, LabelAlertName)
		}

		if _, ok := a.Labels[""]; ok {
			return errors.Errorf("alert %d: label names must not be empty", i)
		}

		item := ingestItem{Fingerprint: Fingerprint(a.Labels), Labels: a.Labels, Annotations: a.Annotations}

		if !a.EndsAt.IsZero() {
			t := a.EndsAt.UTC()
			item.EndsAt = &t
		}

		items = append(items, item)
	}

	// The RPC client hands back PostgREST's error body as the result.
	var res struct {
		Message *string `json:"message"`
	}

	if err := rpc.CallDatabaseFunction(ingestRPC, map[string]interface{}{
		"p_alerts": items,
		"p_source": source,
	}, &res); err != nil {
		return errors.Wrap(err, "failed to ingest alerts")
	}

	if res.Message != nil {
		return errors.Errorf("failed to ingest alerts: %s", *res.Message)
	}

	return nil
}
