package controllers

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func testAlertReceiver(url string, enabled bool, status *v1.AlertReceiverStatus) *v1.AlertReceiver {
	return &v1.AlertReceiver{
		ID:       7,
		Metadata: &v1.Metadata{Name: "ops"},
		Spec: &v1.AlertReceiverSpec{
			Type:    v1.AlertReceiverTypeWebhook,
			Enabled: &enabled,
			Webhook: &v1.AlertReceiverWebhookSpec{URL: url},
		},
		Status: status,
	}
}

func expectAlertReceiverStatus(s *storagemocks.MockStorage, phase v1.AlertReceiverPhase, errContains string) {
	s.On("UpdateAlertReceiver", "7", mock.MatchedBy(func(r *v1.AlertReceiver) bool {
		if r.Spec != nil || r.Metadata != nil || r.Status == nil || r.Status.Phase != phase {
			return false
		}

		if errContains == "" {
			return r.Status.ErrorMessage == ""
		}

		return strings.Contains(r.Status.ErrorMessage, errContains)
	})).Return(nil).Once()
}

func TestAlertReceiverController_Sync(t *testing.T) {
	cases := []struct {
		name     string
		receiver *v1.AlertReceiver
		setup    func(s *storagemocks.MockStorage)
	}{
		{
			name:     "new receiver becomes Ready",
			receiver: testAlertReceiver("https://hooks.example.com/a", true, nil),
			setup: func(s *storagemocks.MockStorage) {
				expectAlertReceiverStatus(s, v1.AlertReceiverPhaseREADY, "")
			},
		},
		{
			name:     "disabled receiver",
			receiver: testAlertReceiver("https://hooks.example.com/a", false, &v1.AlertReceiverStatus{Phase: v1.AlertReceiverPhaseREADY}),
			setup: func(s *storagemocks.MockStorage) {
				expectAlertReceiverStatus(s, v1.AlertReceiverPhaseDISABLED, "")
			},
		},
		{
			name:     "URL without host fails",
			receiver: testAlertReceiver("http://", true, nil),
			setup: func(s *storagemocks.MockStorage) {
				expectAlertReceiverStatus(s, v1.AlertReceiverPhaseFAILED, "with a host")
			},
		},
		{
			name: "ca_cert without a certificate fails",
			receiver: func() *v1.AlertReceiver {
				r := testAlertReceiver("https://hooks.example.com/a", true, nil)
				r.Spec.Webhook.CACert = "not a cert"

				return r
			}(),
			setup: func(s *storagemocks.MockStorage) {
				expectAlertReceiverStatus(s, v1.AlertReceiverPhaseFAILED, "spec.webhook.ca_cert holds no PEM certificate")
			},
		},
		{
			name:     "unchanged status is not written",
			receiver: testAlertReceiver("https://hooks.example.com/a", true, &v1.AlertReceiverStatus{Phase: v1.AlertReceiverPhaseREADY}),
			setup:    func(*storagemocks.MockStorage) {},
		},
		{
			name: "soft-deleted receiver is marked Deleted",
			receiver: func() *v1.AlertReceiver {
				r := testAlertReceiver("https://hooks.example.com/a", true, &v1.AlertReceiverStatus{Phase: v1.AlertReceiverPhaseREADY})
				r.Metadata.DeletionTimestamp = "2026-12-14T00:00:00Z"

				return r
			}(),
			setup: func(s *storagemocks.MockStorage) {
				expectAlertReceiverStatus(s, v1.AlertReceiverPhaseDELETED, "")
			},
		},
		{
			name: "Deleted receiver is removed",
			receiver: func() *v1.AlertReceiver {
				r := testAlertReceiver("https://hooks.example.com/a", true, &v1.AlertReceiverStatus{Phase: v1.AlertReceiverPhaseDELETED})
				r.Metadata.DeletionTimestamp = "2026-12-14T00:00:00Z"

				return r
			}(),
			setup: func(s *storagemocks.MockStorage) {
				s.On("DeleteAlertReceiver", "7").Return(nil).Once()
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := storagemocks.NewMockStorage(t)
			tc.setup(s)

			c, err := NewAlertReceiverController(&AlertReceiverControllerOption{Storage: s})
			require.NoError(t, err)
			require.NoError(t, c.Reconcile(tc.receiver))
		})
	}
}

func TestAlertReceiverController_ReconcileRejectsOtherTypes(t *testing.T) {
	c, err := NewAlertReceiverController(&AlertReceiverControllerOption{})
	require.NoError(t, err)
	assert.Error(t, c.Reconcile(&v1.LogSink{}))
}
