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
			"locale": "en-US",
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
	assert.Equal(t, "en-US", r.Spec.Locale)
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

func TestAlertReceiverWebhookValidateCACert(t *testing.T) {
	var nilHook *AlertReceiverWebhookSpec
	assert.NoError(t, nilHook.ValidateCACert())
	assert.NoError(t, (&AlertReceiverWebhookSpec{}).ValidateCACert())
	assert.NoError(t, (&AlertReceiverWebhookSpec{CACert: " \n"}).ValidateCACert())
	assert.NoError(t, (&AlertReceiverWebhookSpec{CACert: testCACertPEM(t)}).ValidateCACert())

	err := (&AlertReceiverWebhookSpec{CACert: "not a cert"}).ValidateCACert()
	require.Error(t, err)
	assert.Equal(t, "spec.webhook.ca_cert holds no PEM certificate", err.Error())

	err = (&AlertReceiverWebhookSpec{CACert: "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"}).ValidateCACert()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "spec.webhook.ca_cert holds an invalid certificate")
}

func TestAlertReceiverWebhookTLSFieldsRoundTrip(t *testing.T) {
	var hook AlertReceiverWebhookSpec
	require.NoError(t, json.Unmarshal([]byte(`{"url":"https://h","ca_cert":"PEM","insecure_skip_verify":true}`), &hook))
	assert.Equal(t, "PEM", hook.CACert)
	assert.True(t, hook.InsecureSkipVerify)

	out, err := json.Marshal(&AlertReceiverWebhookSpec{URL: "https://h"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"url":"https://h"}`, string(out))
}
