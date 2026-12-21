package alert

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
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

	// Standard Webhooks (https://www.standardwebhooks.com/) headers.
	HeaderWebhookID        = "webhook-id"
	HeaderWebhookTimestamp = "webhook-timestamp"
	HeaderWebhookSignature = "webhook-signature"

	// StaleAnnotation explains a stale notification to receivers that only
	// render annotations (most Alertmanager webhook adapters).
	StaleAnnotation = "stale_message"

	webhookUserAgent = "alert-webhook"
)

// Notification is a claimed outbox row with what is needed to deliver it.
type Notification struct {
	ID           int64                        `json:"id"`
	AlertID      int64                        `json:"alert_id"`
	Event        string                       `json:"event"`
	Payload      NotificationAlert            `json:"payload"`
	Attempts     int                          `json:"attempts"`
	ReceiverID   int                          `json:"receiver_id"`
	ReceiverName string                       `json:"receiver_name"`
	Webhook      *v1.AlertReceiverWebhookSpec `json:"webhook"`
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
	Source       string            `json:"source"`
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

// BuildMessage renders a notification as a webhook message. With consoleURL
// set, externalURL is the console and a built-in rule's alert without its own
// generatorURL links to its detail in the console.
func BuildMessage(n *Notification, consoleURL string) *WebhookMessage {
	a := n.Payload

	status := "firing"
	// Alertmanager sends a zero endsAt for an open alert.
	var endsAt time.Time

	labels := a.Labels
	if labels == nil {
		labels = map[string]string{}
	}

	annotations := make(map[string]string, len(a.Annotations)+3)
	for k, v := range a.Annotations {
		annotations[k] = v
	}

	addReasonText(annotations, labels)

	switch n.Event {
	case EventResolved:
		status = "resolved"
		endsAt = a.EndsAt
	case EventStale:
		annotations[StaleAnnotation] = fmt.Sprintf(
			"No update was received before %s. The source may have stopped reporting, so the current state is unknown.",
			a.EndsAt.UTC().Format(time.RFC3339))
	}

	wa := WebhookAlert{
		Status:       status,
		State:        n.Event,
		Labels:       labels,
		Annotations:  annotations,
		StartsAt:     a.StartsAt,
		EndsAt:       endsAt,
		GeneratorURL: a.GeneratorURL,
		Fingerprint:  a.Fingerprint,
	}

	if consoleURL != "" && wa.GeneratorURL == "" && strings.HasPrefix(a.Source, SourcePrefix) {
		wa.GeneratorURL = AlertDetailURL(consoleURL, labels[LabelWorkspace], n.AlertID)
	}

	return &WebhookMessage{
		Version:           "4",
		GroupKey:          a.Fingerprint,
		Status:            status,
		State:             n.Event,
		Receiver:          n.ReceiverName,
		GroupLabels:       map[string]string{},
		CommonLabels:      wa.Labels,
		CommonAnnotations: wa.Annotations,
		ExternalURL:       consoleURL,
		Alerts:            []WebhookAlert{wa},
	}
}

// allWorkspaces is the console's route segment for every workspace, where a
// global alert is listed.
const allWorkspaces = "_all_"

// AlertDetailURL is the console page that opens alert id: its list, in the
// alert's workspace, with the detail drawer open.
func AlertDetailURL(consoleURL, workspace string, id int64) string {
	if workspace == "" {
		workspace = allWorkspaces
	}

	return consoleURL + "/" + url.PathEscape(workspace) + "/alerts?alert=" + strconv.FormatInt(id, 10)
}

// reasonText renders English summary and description annotations from the
// structured fields of a built-in rule's alert. The text exists only in the
// outgoing message, for receivers that display annotations as they are.
var reasonText = map[string]func(labels, annotations map[string]string) (summary, description string){
	ReasonProbeFailed: func(l, a map[string]string) (string, string) {
		return fmt.Sprintf("Endpoint %s/%s is unavailable", l[LabelWorkspace], l[LabelEndpoint]),
			failureText(a, "consecutive inference requests through the gateway failed.")
	},
	ReasonGatewayUnreachable: func(_, a map[string]string) (string, string) {
		return "The inference gateway is unreachable",
			failureText(a, "consecutive gateway checks failed. Endpoint probes are paused until the gateway answers again.")
	},
}

func failureText(a map[string]string, what string) string {
	if a[AnnotationFailures] == "" {
		return ""
	}

	return fmt.Sprintf("%s %s Last error: %s", a[AnnotationFailures], what, a[AnnotationLastError])
}

// addReasonText fills summary and description from reason unless the alert
// already has them.
func addReasonText(annotations, labels map[string]string) {
	render, ok := reasonText[annotations[AnnotationReason]]
	if !ok {
		return
	}

	summary, description := render(labels, annotations)

	if _, ok := annotations["summary"]; !ok {
		annotations["summary"] = summary
	}

	if _, ok := annotations["description"]; !ok && description != "" {
		annotations["description"] = description
	}
}

// Sign returns the Standard Webhooks signature header value,
// v1,<base64 HMAC-SHA256(key, "<id>.<timestamp>.<body>")>, where secret is
// "whsec_" followed by the base64-encoded key.
func Sign(secret, id string, timestamp int64, body []byte) (string, error) {
	encoded, ok := strings.CutPrefix(secret, v1.AlertReceiverSecretPrefix)
	if !ok {
		return "", errors.Errorf("the webhook secret must start with %s", v1.AlertReceiverSecretPrefix)
	}

	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) == 0 {
		return "", errors.New("the webhook secret must be a base64-encoded key after " + v1.AlertReceiverSecretPrefix)
	}

	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + strconv.FormatInt(timestamp, 10) + "."))
	mac.Write(body)

	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// Outcome is what to do with a notification after a delivery attempt.
type Outcome int

const (
	Delivered Outcome = iota
	Retry
	Dead
)

// Classify maps a receiver's HTTP status to an outcome: 2xx is delivered;
// 408, 429 and 5xx are retried; any other status will not succeed by retrying.
func Classify(statusCode int) Outcome {
	switch {
	case statusCode >= 200 && statusCode < 300:
		return Delivered
	case statusCode == http.StatusRequestTimeout, statusCode == http.StatusTooManyRequests, statusCode >= 500:
		return Retry
	default:
		return Dead
	}
}

func isCertificateError(err error) bool {
	var (
		verifyErr   *tls.CertificateVerificationError
		unknownAuth x509.UnknownAuthorityError
		hostname    x509.HostnameError
		invalid     x509.CertificateInvalidError
	)

	return stderrors.As(err, &verifyErr) || stderrors.As(err, &unknownAuth) ||
		stderrors.As(err, &hostname) || stderrors.As(err, &invalid)
}

// maxErrorBody bounds how much of a receiver's error response is kept.
const maxErrorBody = 512

// Deliver posts n to its receiver once and classifies the result.
func Deliver(ctx context.Context, client *http.Client, n *Notification, consoleURL string, now time.Time) (Outcome, error) {
	if n.Webhook == nil || n.Webhook.URL == "" {
		return Dead, errors.New("receiver has no webhook URL")
	}

	body, err := json.Marshal(BuildMessage(n, consoleURL))
	if err != nil {
		return Dead, errors.Wrap(err, "failed to encode the webhook message")
	}

	ctx, cancel := context.WithTimeout(ctx, time.Duration(n.Webhook.GetTimeoutSeconds())*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.Webhook.URL, bytes.NewReader(body))
	if err != nil {
		return Dead, errors.Wrap(err, "failed to build the webhook request")
	}

	id := strconv.FormatInt(n.ID, 10)

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", webhookUserAgent)
	req.Header.Set(HeaderWebhookID, id)
	req.Header.Set(HeaderWebhookTimestamp, strconv.FormatInt(now.Unix(), 10))

	if n.Webhook.Secret != "" {
		signature, err := Sign(n.Webhook.Secret, id, now.Unix(), body)
		if err != nil {
			return Dead, err
		}

		req.Header.Set(HeaderWebhookSignature, signature)
	}

	resp, err := client.Do(req)
	if err != nil {
		// Retrying cannot reach an address the policy denies, nor change the
		// certificate the receiver presents.
		var blocked *blockedAddressError
		if stderrors.As(err, &blocked) {
			return Dead, blocked
		}

		if isCertificateError(err) {
			return Dead, err
		}

		return Retry, err
	}
	defer resp.Body.Close()

	outcome := Classify(resp.StatusCode)
	if outcome == Delivered {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
		return Delivered, nil
	}

	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))

	return outcome, errors.Errorf("receiver answered HTTP %d: %s", resp.StatusCode, bytes.TrimSpace(snippet))
}
