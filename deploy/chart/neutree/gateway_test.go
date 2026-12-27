package neutree

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
)

func TestGatewayCalloutFlagsAreOptional(t *testing.T) {
	var deployment appsv1.Deployment
	renderedObject(t, renderChart(t, map[string]interface{}{
		"gateway": map[string]interface{}{
			"callout": map[string]interface{}{
				"allowCIDRs":          []interface{}{"10.0.0.0/8"},
				"denyCIDRs":           []interface{}{"169.254.0.0/16"},
				"maxInflightTotal":    64,
				"maxInspectedStreams": 32,
			},
		},
	}), "Deployment", "neutree-gateway", &deployment)

	args := deployment.Spec.Template.Spec.Containers[0].Args
	require.Contains(t, args, "--callout-allow-cidrs=10.0.0.0/8")
	require.Contains(t, args, "--callout-deny-cidrs=169.254.0.0/16")
	require.Contains(t, args, "--callout-max-inflight-total=64")
	require.Contains(t, args, "--callout-max-inspected-streams=32")
}
