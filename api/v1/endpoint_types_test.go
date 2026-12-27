package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEndpointSpecStartupTimeoutSeconds(t *testing.T) {
	cases := []struct {
		name    string
		options map[string]any
		want    int
		wantErr string
	}{
		{name: "no options"},
		{name: "other option only", options: map[string]any{"deploy_mode": "x"}},
		{name: "number", options: map[string]any{StartupTimeoutSecondsKey: float64(300)}, want: 300},
		{name: "million", options: map[string]any{StartupTimeoutSecondsKey: float64(1000000)}, want: 1000000},
		{name: "number over int32", options: map[string]any{StartupTimeoutSecondsKey: float64(3000000000)}, wantErr: "must not exceed 2147483647, got 3000000000"},
		{name: "int", options: map[string]any{StartupTimeoutSecondsKey: 600}, want: 600},
		{name: "int64", options: map[string]any{StartupTimeoutSecondsKey: int64(300)}, want: 300},
		{name: "largest", options: map[string]any{StartupTimeoutSecondsKey: "2147483647"}, want: 2147483647},
		{name: "over int32", options: map[string]any{StartupTimeoutSecondsKey: "2147483648"}, wantErr: "must not exceed 2147483647"},
		{name: "numeric string", options: map[string]any{StartupTimeoutSecondsKey: "300"}, want: 300},
		{name: "zero", options: map[string]any{StartupTimeoutSecondsKey: float64(0)}, wantErr: "got 0"},
		{name: "negative", options: map[string]any{StartupTimeoutSecondsKey: float64(-1)}, wantErr: "got -1"},
		{name: "fractional", options: map[string]any{StartupTimeoutSecondsKey: 0.5}, wantErr: "got 0.5"},
		{name: "non-numeric", options: map[string]any{StartupTimeoutSecondsKey: "abc"}, wantErr: "got abc"},
		{name: "null", options: map[string]any{StartupTimeoutSecondsKey: nil}, wantErr: "must be a positive integer"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := (&EndpointSpec{DeploymentOptions: tc.options}).StartupTimeoutSeconds()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tc.want, got)
		})
	}
}
