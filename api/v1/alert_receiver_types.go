package v1

import (
	"strconv"

	"github.com/neutree-ai/neutree/pkg/scheme"
)

type AlertReceiverPhase string

const (
	AlertReceiverPhasePENDING  AlertReceiverPhase = "Pending"
	AlertReceiverPhaseREADY    AlertReceiverPhase = "Ready"
	AlertReceiverPhaseDISABLED AlertReceiverPhase = "Disabled"
	AlertReceiverPhaseFAILED   AlertReceiverPhase = "Failed"
	AlertReceiverPhaseDELETED  AlertReceiverPhase = "Deleted"
)

const (
	AlertReceiverTypeWebhook = "webhook"

	// AlertReceiverDefaultTimeoutSeconds is used when spec.webhook.timeout_seconds is unset.
	AlertReceiverDefaultTimeoutSeconds = 10

	// AlertReceiverSecretPrefix starts a webhook secret; the base64-encoded
	// signing key follows, as in Standard Webhooks.
	AlertReceiverSecretPrefix = "whsec_"
)

// AlertReceiver is where alerts are sent. It is global (no workspace), like
// LogSink; spec.match_labels.workspace limits it to one workspace's alerts.
type AlertReceiver struct {
	APIVersion string               `json:"api_version,omitempty"`
	ID         int                  `json:"id,omitempty"`
	Kind       string               `json:"kind,omitempty"`
	Metadata   *Metadata            `json:"metadata,omitempty"`
	Spec       *AlertReceiverSpec   `json:"spec,omitempty"`
	Status     *AlertReceiverStatus `json:"status,omitempty"`
}

type AlertReceiverSpec struct {
	Type string `json:"type"`
	// Locale is the BCP 47 tag of the language the notification text is
	// rendered in. It must be one of the locales GET /api/v1/locales lists.
	Locale  string                    `json:"locale"`
	Enabled *bool                     `json:"enabled,omitempty"`
	Webhook *AlertReceiverWebhookSpec `json:"webhook,omitempty"`
	// MatchLabels limits the receiver to alerts carrying every one of these
	// labels with the same value. Empty means every alert.
	MatchLabels map[string]string `json:"match_labels,omitempty"`
}

// IsEnabled reports whether the receiver gets alerts; an unset value means enabled.
func (in *AlertReceiverSpec) IsEnabled() bool {
	if in == nil || in.Enabled == nil {
		return true
	}

	return *in.Enabled
}

type AlertReceiverWebhookSpec struct {
	URL string `json:"url"`
	// Secret signs each request (webhook-signature): "whsec_" + base64 key.
	// Without one, requests are unsigned. Write-only: reads never return it,
	// and a write without it keeps the stored one.
	Secret         string `json:"secret,omitempty" api:"-"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
	// CACert is a PEM bundle trusted in addition to the system roots, for a
	// receiver whose certificate is self-signed or issued by a private CA.
	CACert string `json:"ca_cert,omitempty"`
	// InsecureSkipVerify accepts any certificate the receiver presents.
	InsecureSkipVerify bool `json:"insecure_skip_verify,omitempty"`
}

// ValidateCACert checks that a non-empty ca_cert holds parseable PEM certificates.
func (in *AlertReceiverWebhookSpec) ValidateCACert() error {
	if in == nil {
		return nil
	}

	return validateCACert("spec.webhook.ca_cert", in.CACert)
}

// GetTimeoutSeconds returns the request timeout, or the default when unset.
func (in *AlertReceiverWebhookSpec) GetTimeoutSeconds() int {
	if in == nil || in.TimeoutSeconds <= 0 {
		return AlertReceiverDefaultTimeoutSeconds
	}

	return in.TimeoutSeconds
}

// AlertReceiverStatus is written by the controller only. Delivery results are
// kept per notification, not here.
type AlertReceiverStatus struct {
	Phase              AlertReceiverPhase `json:"phase,omitempty"`
	LastTransitionTime string             `json:"last_transition_time,omitempty"`
	ErrorMessage       string             `json:"error_message,omitempty"`
}

func (obj *AlertReceiver) GetName() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Name
}

func (obj *AlertReceiver) GetWorkspace() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.Workspace
}

func (obj *AlertReceiver) GetLabels() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Labels
}

func (obj *AlertReceiver) SetLabels(labels map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Labels = labels
}

func (obj *AlertReceiver) GetAnnotations() map[string]string {
	if obj.Metadata == nil {
		return nil
	}

	return obj.Metadata.Annotations
}

func (obj *AlertReceiver) SetAnnotations(annotations map[string]string) {
	if obj.Metadata == nil {
		obj.Metadata = &Metadata{}
	}

	obj.Metadata.Annotations = annotations
}

func (obj *AlertReceiver) GetCreationTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.CreationTimestamp
}

func (obj *AlertReceiver) GetUpdateTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.UpdateTimestamp
}

func (obj *AlertReceiver) GetDeletionTimestamp() string {
	if obj.Metadata == nil {
		return ""
	}

	return obj.Metadata.DeletionTimestamp
}

func (obj *AlertReceiver) GetSpec() interface{} {
	return obj.Spec
}

func (obj *AlertReceiver) GetStatus() interface{} {
	return obj.Status
}

func (obj *AlertReceiver) GetKind() string {
	return obj.Kind
}

func (obj *AlertReceiver) SetKind(kind string) {
	obj.Kind = kind
}

func (obj *AlertReceiver) GetID() string {
	return strconv.Itoa(obj.ID)
}

func (obj *AlertReceiver) SetID(id string) {
	obj.ID, _ = strconv.Atoi(id)
}

func (obj *AlertReceiver) GetMetadata() interface{} {
	return obj.Metadata
}

// AlertReceiverList is a list of AlertReceiver resources
type AlertReceiverList struct {
	Kind  string          `json:"kind"`
	Items []AlertReceiver `json:"items"`
}

func (in *AlertReceiverList) GetKind() string {
	return in.Kind
}

func (in *AlertReceiverList) SetKind(kind string) {
	in.Kind = kind
}

func (in *AlertReceiverList) GetItems() []scheme.Object {
	var objs []scheme.Object
	for i := range in.Items {
		objs = append(objs, &in.Items[i])
	}

	return objs
}

func (in *AlertReceiverList) SetItems(objs []scheme.Object) {
	items := make([]AlertReceiver, len(objs))
	for i, obj := range objs {
		items[i] = *obj.(*AlertReceiver) //nolint:errcheck
	}

	in.Items = items
}
