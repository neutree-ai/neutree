// Package alert holds what the notification outbox and the alert rules share:
// the Alertmanager-compatible payloads, fingerprints, webhook delivery and the
// database calls that record alerts.
package alert

import (
	"time"

	"github.com/pkg/errors"
	"github.com/prometheus/common/model"
)

const (
	LabelAlertName = "alertname"
	// LabelWorkspace scopes an alert to a workspace; without it the alert is global.
	LabelWorkspace = "workspace"
	LabelEndpoint  = "endpoint"

	// Built-in rules store no display text: their annotations hold only these
	// structured fields, and the UI and the webhook render text from reason.
	AnnotationReason    = "reason"
	AnnotationFailures  = "failures"
	AnnotationLastError = "last_error"

	ReasonProbeFailed        = "probe_failed"
	ReasonGatewayUnreachable = "gateway_unreachable"

	ingestRPC = "ingest_alerts"
)

// PostableAlert is one item of Alertmanager's POST /api/v2/alerts body.
type PostableAlert struct {
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	StartsAt     time.Time         `json:"startsAt,omitempty"`
	EndsAt       time.Time         `json:"endsAt,omitempty"`
	GeneratorURL string            `json:"generatorURL,omitempty"`
}

// Record is one item of the ingest_alerts RPC. A nil StartsAt means now; a
// nil EndsAt means firing until the default lease runs out.
type Record struct {
	Fingerprint  string            `json:"fingerprint"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	StartsAt     *time.Time        `json:"starts_at,omitempty"`
	EndsAt       *time.Time        `json:"ends_at,omitempty"`
	GeneratorURL string            `json:"generator_url,omitempty"`
}

// IngestResult counts what one ingest call did.
type IngestResult struct {
	Created   int `json:"created"`
	Refreshed int `json:"refreshed"`
	Resolved  int `json:"resolved"`
	Ignored   int `json:"ignored"`
}

// Fingerprint identifies an alert by its labels, exactly as Prometheus and
// Alertmanager do, so the same alert from either side dedupes to one row.
func Fingerprint(labels map[string]string) string {
	set := make(model.LabelSet, len(labels))
	for name, value := range labels {
		set[model.LabelName(name)] = model.LabelValue(value)
	}

	return set.Fingerprint().String()
}

// Prepare validates alerts and turns them into ingest records.
func Prepare(alerts []PostableAlert) ([]Record, error) {
	records := make([]Record, 0, len(alerts))

	for i := range alerts {
		a := &alerts[i]

		if a.Labels[LabelAlertName] == "" {
			return nil, errors.Errorf("alert %d: label %q is required", i, LabelAlertName)
		}

		for name := range a.Labels {
			if name == "" {
				return nil, errors.Errorf("alert %d: label names must not be empty", i)
			}
		}

		r := Record{
			Fingerprint:  Fingerprint(a.Labels),
			Labels:       a.Labels,
			Annotations:  a.Annotations,
			GeneratorURL: a.GeneratorURL,
		}

		if !a.StartsAt.IsZero() {
			t := a.StartsAt.UTC()
			r.StartsAt = &t
		}

		if !a.EndsAt.IsZero() {
			t := a.EndsAt.UTC()
			r.EndsAt = &t
		}

		records = append(records, r)
	}

	return records, nil
}

// RPCCaller calls a database function; storage.Storage implements it with
// the service_role token.
type RPCCaller interface {
	CallDatabaseFunction(name string, params map[string]interface{}, result interface{}) error
}

// Ingest records alerts as neutree-core, tagging them with source.
func Ingest(rpc RPCCaller, alerts []PostableAlert, source string) (*IngestResult, error) {
	records, err := Prepare(alerts)
	if err != nil {
		return nil, err
	}

	if len(records) == 0 {
		return &IngestResult{}, nil
	}

	// The RPC client hands back PostgREST's error body as the result.
	var res struct {
		IngestResult
		Message *string `json:"message"`
	}

	if err := rpc.CallDatabaseFunction(ingestRPC, map[string]interface{}{
		"p_alerts": records,
		"p_source": source,
	}, &res); err != nil {
		return nil, errors.Wrap(err, "failed to ingest alerts")
	}

	if res.Message != nil {
		return nil, errors.Errorf("failed to ingest alerts: %s", *res.Message)
	}

	return &res.IngestResult, nil
}
