package alert

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// Notification events. A stale alert is still open, so its webhook status is
// "firing"; the event and the state field tell it apart.
const (
	EventFiring   = "firing"
	EventStale    = "stale"
	EventResolved = "resolved"

	HeaderEvent     = "X-Neutree-Event"
	HeaderDelivery  = "X-Neutree-Delivery"
	HeaderSignature = "X-Neutree-Signature"

	// StaleAnnotation explains a stale notification to receivers that only
	// render annotations (most Alertmanager webhook adapters).
	StaleAnnotation = "neutree_stale"
)

// Notification is a claimed outbox row with what is needed to deliver it.
type Notification struct {
	ID                int64                        `json:"id"`
	AlertID           int64                        `json:"alert_id"`
	Event             string                       `json:"event"`
	Payload           NotificationAlert            `json:"payload"`
	Attempts          int                          `json:"attempts"`
	ReceiverID        int                          `json:"receiver_id"`
	ReceiverName      string                       `json:"receiver_name"`
	ReceiverWorkspace *string                      `json:"receiver_workspace"`
	Webhook           *v1.AlertReceiverWebhookSpec `json:"webhook"`
}

// NotificationAlert is the alert as it was when the event happened.
type NotificationAlert struct {
	Fingerprint  string            `json:"fingerprint"`
	State        string            `json:"state"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"starts_at"`
	EndsAt       time.Time         `json:"ends_at"`
	StaleAt      *time.Time        `json:"stale_at"`
	ResolvedAt   *time.Time        `json:"resolved_at"`
	GeneratorURL string            `json:"generator_url"`
}

// WebhookMessage follows Alertmanager's webhook payload (version 4), one alert
// per message, so existing Alertmanager webhook adapters can receive it.
// State is an addition that also distinguishes stale.
type WebhookMessage struct {
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	TruncatedAlerts   int               `json:"truncatedAlerts"`
	Status            string            `json:"status"`
	State             string            `json:"state"`
	Receiver          string            `json:"receiver"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Alerts            []WebhookAlert    `json:"alerts"`
}

type WebhookAlert struct {
	Status       string            `json:"status"`
	State        string            `json:"state"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	Fingerprint  string            `json:"fingerprint"`
}

// BuildMessage renders a notification as a webhook message.
func BuildMessage(n *Notification) *WebhookMessage {
	a := n.Payload

	status := "firing"
	// Alertmanager sends a zero endsAt for an open alert.
	var endsAt time.Time

	annotations := make(map[string]string, len(a.Annotations)+1)
	for k, v := range a.Annotations {
		annotations[k] = v
	}

	switch n.Event {
	case EventResolved:
		status = "resolved"
		endsAt = a.EndsAt
	case EventStale:
		annotations[StaleAnnotation] = fmt.Sprintf(
			"No update was received before %s. The source may have stopped reporting, so the current state is unknown.",
			a.EndsAt.UTC().Format(time.RFC3339))
	}

	labels := a.Labels
	if labels == nil {
		labels = map[string]string{}
	}

	return &WebhookMessage{
		Version:           "4",
		GroupKey:          a.Fingerprint,
		Status:            status,
		State:             n.Event,
		Receiver:          n.ReceiverName,
		GroupLabels:       map[string]string{},
		CommonLabels:      labels,
		CommonAnnotations: annotations,
		Alerts: []WebhookAlert{{
			Status:       status,
			State:        n.Event,
			Labels:       labels,
			Annotations:  annotations,
			StartsAt:     a.StartsAt,
			EndsAt:       endsAt,
			GeneratorURL: a.GeneratorURL,
			Fingerprint:  a.Fingerprint,
		}},
	}
}

// Sign returns the X-Neutree-Signature value: t=<unix seconds>,v1=<hex
// HMAC-SHA256(secret, "<t>.<body>")>. The timestamp lets a receiver refuse
// replays.
func Sign(secret string, timestamp int64, body []byte) string {
	t := strconv.FormatInt(timestamp, 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(t))
	mac.Write([]byte("."))
	mac.Write(body)

	return "t=" + t + ",v1=" + hex.EncodeToString(mac.Sum(nil))
}

// Outcome is what to do with a notification after a delivery attempt.
type Outcome int

const (
	Delivered Outcome = iota
	Retry
	Dead
)

// Classify maps a delivery result to an outcome: 2xx is delivered; network
// errors, 408, 429 and 5xx are retried; any other status will not succeed by
// retrying.
func Classify(statusCode int, err error) Outcome {
	if err != nil {
		return Retry
	}

	switch {
	case statusCode >= 200 && statusCode < 300:
		return Delivered
	case statusCode == http.StatusRequestTimeout, statusCode == http.StatusTooManyRequests, statusCode >= 500:
		return Retry
	default:
		return Dead
	}
}

// maxErrorBody bounds how much of a receiver's error response is kept.
const maxErrorBody = 512

// NewWebhookClient returns the client deliveries use. Redirects are not
// followed: a redirected POST would be replayed as a GET.
func NewWebhookClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Deliver posts n to its receiver once and classifies the result.
func Deliver(ctx context.Context, client *http.Client, n *Notification, now time.Time) (Outcome, error) {
	if n.Webhook == nil || n.Webhook.URL == "" {
		return Dead, errors.New("receiver has no webhook URL")
	}

	body, err := json.Marshal(BuildMessage(n))
	if err != nil {
		return Dead, errors.Wrap(err, "failed to encode the webhook message")
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(n.Webhook.GetTimeoutSeconds())*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.Webhook.URL, bytes.NewReader(body))
	if err != nil {
		return Dead, errors.Wrap(err, "failed to build the webhook request")
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "neutree-alert")
	req.Header.Set(HeaderEvent, n.Event)
	req.Header.Set(HeaderDelivery, strconv.FormatInt(n.ID, 10))

	if n.Webhook.Secret != "" {
		req.Header.Set(HeaderSignature, Sign(n.Webhook.Secret, now.Unix(), body))
	}

	resp, err := client.Do(req)
	if err != nil {
		return Classify(0, err), err
	}
	defer resp.Body.Close()

	outcome := Classify(resp.StatusCode, nil)
	if outcome == Delivered {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return Delivered, nil
	}

	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))

	return outcome, errors.Errorf("receiver answered HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(snippet))
}
