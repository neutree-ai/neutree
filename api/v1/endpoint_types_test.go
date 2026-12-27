package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEndpointSpecStartupTimeoutSeconds(t *testing.T) {
	cases := []struct {
		name           string
		options        map[string]any
		want           int
		wantConfigured bool
		wantErr        string
	}{
		{name: "no options"},
		{name: "other option only", options: map[string]any{"deploy_mode": "x"}},
		{name: "number", options: map[string]any{StartupTimeoutSecondsKey: float64(300)}, want: 300, wantConfigured: true},
		{name: "numeric string", options: map[string]any{StartupTimeoutSecondsKey: "300"}, want: 300, wantConfigured: true},
		{name: "zero", options: map[string]any{StartupTimeoutSecondsKey: float64(0)}, wantConfigured: true, wantErr: "got 0"},
		{name: "negative", options: map[string]any{StartupTimeoutSecondsKey: float64(-1)}, wantConfigured: true, wantErr: "got -1"},
		{name: "fractional", options: map[string]any{StartupTimeoutSecondsKey: 0.5}, wantConfigured: true, wantErr: "got 0.5"},
		{name: "non-numeric", options: map[string]any{StartupTimeoutSecondsKey: "abc"}, wantConfigured: true, wantErr: "got abc"},
		{name: "null", options: map[string]any{StartupTimeoutSecondsKey: nil}, wantConfigured: true, wantErr: "must be a positive integer"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, configured, err := (&EndpointSpec{DeploymentOptions: tc.options}).StartupTimeoutSeconds()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantConfigured, configured)
		})
	}
}
