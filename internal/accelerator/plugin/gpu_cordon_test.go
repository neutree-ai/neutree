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
	dc := &accelerator.DeviceCordonContext{}
	labels := map[string]string{NvidiaGPUDiscoveryLabelKey: NvidiaGPUDiscoveryLabelValue}
	annotations := map[string]string{
		"hami.io/device-cordon":          " GPU-a, ,GPU-b,",
		"neutree.ai/accelerator-devices": "invalid",
	}
	require.True(t, provider.MatchNode(labels))
	_, err := provider.DeviceCordonStatus(dc, "worker", labels, annotations)
	require.ErrorIs(t, err, accelerator.ErrDeviceCordonUnavailable)

	labels[NvidiaGPUVirtualizationLabelKey] = "true"
	delete(labels, NvidiaGPUDiscoveryLabelKey)
	require.False(t, provider.MatchNode(labels))
	disabled, err := provider.DeviceCordonStatus(dc, "worker", labels, annotations)
	require.NoError(t, err)
	require.Equal(t, []string{"GPU-a", "GPU-b"}, disabled)
	disabled, err = provider.DeviceCordonStatus(dc, "worker", labels, nil)
	require.NoError(t, err)
	require.Empty(t, disabled)
}

func TestSetDeviceCordonsRechecksHAMiScope(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "worker",
		Labels:      map[string]string{NvidiaGPUDiscoveryLabelKey: "true", NvidiaGPUVirtualizationLabelKey: "false"},
		Annotations: map[string]string{deviceCordonAnnotation: "GPU-a"},
	}}
	writer := fake.NewClientBuilder().WithObjects(node).Build()
	provider := &GPUAcceleratorPlugin{}
	require.True(t, provider.MatchNode(node.Labels))
	_, err := provider.SetDeviceCordons(t.Context(), &accelerator.DeviceCordonContext{}, node.Name, nil, writer)
	require.ErrorIs(t, err, accelerator.ErrDeviceCordonUnavailable)
}
