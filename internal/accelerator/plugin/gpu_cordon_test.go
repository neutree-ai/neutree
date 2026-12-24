package plugin

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func TestDeviceCordonStatus(t *testing.T) {
	provider := &GPUAcceleratorPlugin{}
	node := &accelerator.DeviceCordonContext{
		Labels: map[string]string{NvidiaGPUDiscoveryLabelKey: NvidiaGPUDiscoveryLabelValue},
		Annotations: map[string]string{
			"hami.io/device-cordon":          " GPU-a, ,GPU-b,",
			"neutree.ai/accelerator-devices": "invalid",
		},
	}
	require.True(t, provider.MatchNode(node.Labels))
	status, err := provider.DeviceCordonStatus(node)
	require.NoError(t, err)
	require.False(t, status.Managed)
	require.Empty(t, status.Disabled)

	node.Labels[NvidiaGPUVirtualizationLabelKey] = "true"
	delete(node.Labels, NvidiaGPUDiscoveryLabelKey)
	require.False(t, provider.MatchNode(node.Labels))
	status, err = provider.DeviceCordonStatus(node)
	require.NoError(t, err)
	require.True(t, status.Managed)
	require.Equal(t, []string{"GPU-a", "GPU-b"}, status.Disabled)
	node.Annotations = nil
	status, err = provider.DeviceCordonStatus(node)
	require.NoError(t, err)
	require.True(t, status.Managed)
	require.Empty(t, status.Disabled)
}

func TestSetDeviceCordonsRechecksHAMiScope(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "worker",
		Labels:      map[string]string{NvidiaGPUDiscoveryLabelKey: "true", NvidiaGPUVirtualizationLabelKey: "false"},
		Annotations: map[string]string{deviceCordonAnnotation: "GPU-a"},
	}}
	target := &accelerator.DeviceCordonContext{
		Client: fake.NewClientBuilder().WithObjects(node).Build(), NodeName: node.Name,
		Labels: map[string]string{NvidiaGPUVirtualizationLabelKey: "true"},
	}
	provider := &GPUAcceleratorPlugin{}
	require.True(t, provider.MatchNode(node.Labels))
	require.ErrorContains(t, provider.SetDeviceCordons(t.Context(), target, nil), "outside device scheduling scope")
}
