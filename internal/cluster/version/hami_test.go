package version

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSupportsVirtualizationClusterVersion(t *testing.T) {
	tt := []struct {
		name      string
		version   string
		supported bool
		wantErr   bool
	}{
		{name: "empty version is unsupported"},
		{name: "v1 shorthand is unsupported", version: "v1"},
		{name: "older release is unsupported", version: "v1.0.1"},
		{name: "minimum version is supported", version: "v1.1.0", supported: true},
		{name: "nightly with minimum base version is supported", version: "v1.1.0-nightly-20260418", supported: true},
		{name: "newer version is supported", version: "v1.2.0", supported: true},
		{name: "prerelease uses base version", version: "v1.1.0-rc.1", supported: true},
		{name: "invalid version returns error", version: "nightly", wantErr: true},
	}

	for _, testCase := range tt {
		t.Run(testCase.name, func(t *testing.T) {
			supported, err := SupportsVirtualizationClusterVersion(testCase.version)
			if testCase.wantErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, testCase.supported, supported)
		})
	}
}

func TestSelectHAMiImageProfile(t *testing.T) {
	for _, version := range []string{"", "v1.0.1"} {
		_, err := SelectHAMiImageProfile(version)
		require.ErrorContains(t, err, "requires cluster version >= v1.1.0")
	}

	_, err := SelectHAMiImageProfile("nightly")
	require.ErrorContains(t, err, "failed to parse version")

	for _, test := range []struct{ version, chart, extender string }{
		{"v1.1.0", "v2.9.0", "projecthami/hami:v2.9.0"},
		{"v1.2.1", "v2.9.0", "projecthami/hami:v2.9.0"},
		{"v1.3.0-rc.1", "v2.10.0", "neutree/hami:v2.10.0-p1"},
		{"v1.3.0", "v2.10.0", "neutree/hami:v2.10.0-p1"},
		{"v1.3.0+build.1", "v2.10.0", "neutree/hami:v2.10.0-p1"},
		{"v1.3.1-rc.1", "v2.10.0", "neutree/hami:v2.10.0-p2"},
		{"v1.4.0-alpha.3", "v2.10.0", "neutree/hami:v2.10.0-p2"},
	} {
		t.Run(test.version, func(t *testing.T) {
			profile, err := SelectHAMiImageProfile(test.version)
			require.NoError(t, err)
			assert.Equal(t, test.chart, profile.ChartVersion)
			assert.Equal(t, test.extender, profile.ExtenderRepository+":"+profile.ExtenderTag)
			assert.Equal(t, "projecthami/hami", profile.DevicePluginRepository)
			assert.Equal(t, test.chart, profile.DevicePluginTag)
		})
	}
}
