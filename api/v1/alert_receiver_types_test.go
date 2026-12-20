package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAlertReceiverSpecIsEnabled(t *testing.T) {
	enabled, disabled := true, false

	var nilSpec *AlertReceiverSpec
	assert.True(t, nilSpec.IsEnabled())
	assert.True(t, (&AlertReceiverSpec{}).IsEnabled())
	assert.True(t, (&AlertReceiverSpec{Enabled: &enabled}).IsEnabled())
	assert.False(t, (&AlertReceiverSpec{Enabled: &disabled}).IsEnabled())
}

func TestAlertReceiverWebhookGetTimeoutSeconds(t *testing.T) {
	var nilHook *AlertReceiverWebhookSpec
	assert.Equal(t, AlertReceiverDefaultTimeoutSeconds, nilHook.GetTimeoutSeconds())
	assert.Equal(t, AlertReceiverDefaultTimeoutSeconds, (&AlertReceiverWebhookSpec{}).GetTimeoutSeconds())
	assert.Equal(t, 30, (&AlertReceiverWebhookSpec{TimeoutSeconds: 30}).GetTimeoutSeconds())
}

func TestAlertReceiverJSONRoundTrip(t *testing.T) {
	raw := `{
		"api_version": "v1",
		"kind": "AlertReceiver",
		"metadata": {"name": "ops"},
		"spec": {
			"type": "webhook",
			"enabled": false,
			"webhook": {"url": "https://hooks.example.com/a", "secret": "s", "timeout_seconds": 5},
			"match_labels": {"workspace": "default", "severity": "critical"}
		},
		"status": {"phase": "Ready"}
	}`

	var r AlertReceiver
	require.NoError(t, json.Unmarshal([]byte(raw), &r))

	assert.Equal(t, "ops", r.GetName())
	assert.Empty(t, r.GetWorkspace())
	assert.Equal(t, AlertReceiverTypeWebhook, r.Spec.Type)
	assert.False(t, r.Spec.IsEnabled())
	assert.Equal(t, "s", r.Spec.Webhook.Secret)
	assert.Equal(t, 5, r.Spec.Webhook.GetTimeoutSeconds())
	assert.Equal(t, map[string]string{"workspace": "default", "severity": "critical"}, r.Spec.MatchLabels)
	assert.Equal(t, AlertReceiverPhaseREADY, r.Status.Phase)

	out, err := json.Marshal(&r)
	require.NoError(t, err)

	var back AlertReceiver
	require.NoError(t, json.Unmarshal(out, &back))
	assert.Equal(t, r, back)
}
