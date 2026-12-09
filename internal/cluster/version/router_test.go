package version

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSupportsRouterMultiProtocol(t *testing.T) {
	for _, tc := range []struct {
		version       string
		want, invalid bool
	}{
		{"v1.3.0", false, false}, {"v1.4.0-alpha.1", false, false},
		{"v1.4.0-alpha.2", false, false}, {"v1.4.0-alpha.3", false, false},
		{"v1.4.0-alpha.4", true, false}, {"v1.4.0-rc.1", true, false},
		{"v1.4.0-nightly-20261210", true, false}, {"v1.4.0", true, false},
		{"", false, true}, {"custom", false, true}, {" v1.4.0 ", false, true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			got, err := SupportsRouterMultiProtocol(tc.version)
			require.Equal(t, tc.invalid, err != nil)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestSupportsRouterClientConfig(t *testing.T) {
	cases := []struct {
		name      string
		version   string
		supported bool
		wantErr   bool
	}{
		{name: "below gate", version: "v1.2.0"},
		{name: "gate is excluded", version: "v1.2.1"},
		{name: "gate prerelease is excluded", version: "v1.2.1-rc.1"},
		{name: "next patch prerelease is supported", version: "v1.2.2-rc.1", supported: true},
		{name: "current release is supported", version: "v1.3.0", supported: true},
		{name: "invalid version", version: "custom", wantErr: true},
		{name: "surrounding whitespace", version: " v1.3.0 ", wantErr: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			supported, err := SupportsRouterClientConfig(testCase.version)
			if testCase.wantErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, testCase.supported, supported)
		})
	}
}
