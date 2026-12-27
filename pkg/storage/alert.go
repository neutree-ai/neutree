package storage

// Alert states. An alert is stale when its sender stopped refreshing it; only
// an explicit resolve closes it.
const (
	AlertStateFiring   = "firing"
	AlertStateStale    = "stale"
	AlertStateResolved = "resolved"
)

// Alert is a row of api.alerts.
type Alert struct {
	ID             int64             `json:"id"`
	Fingerprint    string            `json:"fingerprint"`
	Workspace      *string           `json:"workspace"`
	AlertName      string            `json:"alertname"`
	Labels         map[string]string `json:"labels"`
	Annotations    map[string]string `json:"annotations"`
	State          string            `json:"state"`
	StartsAt       string            `json:"starts_at"`
	EndsAt         string            `json:"ends_at"`
	LastReceivedAt string            `json:"last_received_at"`
	StaleAt        *string           `json:"stale_at"`
	ResolvedAt     *string           `json:"resolved_at"`
	GeneratorURL   string            `json:"generator_url"`
	Source         string            `json:"source"`
}
