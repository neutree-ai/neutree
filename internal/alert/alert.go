// Package alert holds what the alert ingest API, the notification outbox and
// the alert rules share: the Alertmanager-compatible payloads, fingerprints,
// webhook delivery and the database calls that record alerts.
package alert

import (
	"fmt"
	"time"

	"github.com/pkg/errors"
	"github.com/prometheus/common/model"
)

const (
	LabelAlertName = "alertname"
	// LabelWorkspace scopes an alert to a workspace; without it the alert is global.
	LabelWorkspace = "workspace"

	// MaxAlertsPerRequest bounds one ingest call; the RPC enforces the same limit.
	MaxAlertsPerRequest = 1000

	// SourceExternal marks alerts written through the ingest API.
	SourceExternal = "external"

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

// ValidationError is an ingest request the caller has to fix.
type ValidationError struct {
	msg string
}

func (e *ValidationError) Error() string {
	return e.msg
}

func invalid(format string, args ...interface{}) error {
	return &ValidationError{msg: fmt.Sprintf(format, args...)}
}

// Prepare validates alerts and turns them into ingest records.
func Prepare(alerts []PostableAlert) ([]Record, error) {
	if len(alerts) > MaxAlertsPerRequest {
		return nil, invalid("too many alerts: %d, at most %d per request", len(alerts), MaxAlertsPerRequest)
	}

	records := make([]Record, 0, len(alerts))

	for i := range alerts {
		a := &alerts[i]

		if a.Labels[LabelAlertName] == "" {
			return nil, invalid("alert %d: label %q is required", i, LabelAlertName)
		}

		for name := range a.Labels {
			if name == "" {
				return nil, invalid("alert %d: label names must not be empty", i)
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

// IngestParams are the ingest_alerts RPC parameters.
func IngestParams(records []Record, source string) map[string]interface{} {
	return map[string]interface{}{
		"p_alerts": records,
		"p_source": source,
	}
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

	// The RPC client returns an error body as the result, so require every
	// field to tell a result from an error object.
	var raw struct {
		Created   *int `json:"created"`
		Refreshed *int `json:"refreshed"`
		Resolved  *int `json:"resolved"`
		Ignored   *int `json:"ignored"`
	}

	if err := rpc.CallDatabaseFunction(ingestRPC, IngestParams(records, source), &raw); err != nil {
		return nil, errors.Wrap(err, "failed to ingest alerts")
	}

	if raw.Created == nil || raw.Refreshed == nil || raw.Resolved == nil || raw.Ignored == nil {
		return nil, errors.New("failed to ingest alerts: unexpected response")
	}

	return &IngestResult{
		Created:   *raw.Created,
		Refreshed: *raw.Refreshed,
		Resolved:  *raw.Resolved,
		Ignored:   *raw.Ignored,
	}, nil
}
