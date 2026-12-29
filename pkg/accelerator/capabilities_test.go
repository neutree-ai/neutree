package accelerator

import (
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestCapabilityRequirements(t *testing.T) {
	cluster := &v1.Cluster{
		Spec:   &v1.ClusterSpec{Type: v1.KubernetesClusterType},
		Status: &v1.ClusterStatus{Version: "v1.4.0"},
	}
	requirements := CapabilityRequirements{ClusterTypes: []string{v1.KubernetesClusterType}, MinClusterVersion: "1.3.1-0"}
	require.True(t, CapabilityDeviceCordon.Enabled(cluster))
	require.True(t, requirements.Supports(cluster))

	requirements.Requires = []Capability{CapabilityVirtualization}
	require.True(t, requirements.SupportsCluster(cluster))
	require.False(t, requirements.Supports(cluster))
	cluster.Spec.AcceleratorVirtualization = &v1.AcceleratorVirtualizationSpec{Enabled: true}
	require.True(t, requirements.Supports(cluster))
}
