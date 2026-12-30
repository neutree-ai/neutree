package neutree

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGatewayCalloutFlags(t *testing.T) {
	resources := renderChart(t, map[string]interface{}{
		"fullnameOverride": "custom",
		"gateway": map[string]interface{}{
			"callout": map[string]interface{}{
				"allowCIDRs":          []interface{}{"10.0.0.0/8"},
				"denyCIDRs":           []interface{}{"169.254.0.0/16"},
				"maxInflightTotal":    64,
				"maxInspectedStreams": 32,
			},
		},
	})

	api := podSpec(t, resources, "Deployment", "custom-api")
	require.Contains(t, api.Containers[0].Args, "--callout-builtin-base-url=http://custom-callout-service:8090")

	args := podSpec(t, resources, "Deployment", "custom-gateway").Containers[0].Args
	require.Contains(t, args, "--callout-trusted-host=custom-callout-service:8090")
	require.Contains(t, args, "--callout-allow-cidrs=10.0.0.0/8")
	require.Contains(t, args, "--callout-deny-cidrs=169.254.0.0/16")
	require.Contains(t, args, "--callout-max-inflight-total=64")
	require.Contains(t, args, "--callout-max-inspected-streams=32")
}
