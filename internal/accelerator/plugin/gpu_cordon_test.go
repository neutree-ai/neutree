package plugin

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func TestDeviceCordonStatus(t *testing.T) {
	provider := &GPUAcceleratorPlugin{}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:   "worker",
		Labels: map[string]string{NvidiaGPUDiscoveryLabelKey: NvidiaGPUDiscoveryLabelValue},
	}}
	dc := &accelerator.DeviceCordonContext{Client: fake.NewClientBuilder().WithObjects(node).Build()}
	require.True(t, provider.MatchNode(node.Labels))
	_, err := provider.DeviceCordonStatus(t.Context(), dc, node.Name)
	require.ErrorIs(t, err, accelerator.ErrDeviceCordonUnavailable)

	node.Labels = map[string]string{NvidiaGPUVirtualizationLabelKey: "true"}
	node.Annotations = map[string]string{
		"hami.io/device-cordon":          " GPU-a, ,GPU-b,",
		"neutree.ai/accelerator-devices": "invalid",
	}
	require.NoError(t, dc.Client.Update(t.Context(), node))
	require.False(t, provider.MatchNode(node.Labels))
	disabled, err := provider.DeviceCordonStatus(t.Context(), dc, node.Name)
	require.NoError(t, err)
	require.Equal(t, []string{"GPU-a", "GPU-b"}, disabled)

	disabled, err = provider.SetDeviceCordons(t.Context(), dc, node.Name, nil)
	require.NoError(t, err)
	require.Empty(t, disabled)
	disabled, err = provider.DeviceCordonStatus(t.Context(), dc, node.Name)
	require.NoError(t, err)
	require.Empty(t, disabled)

	_, err = provider.DeviceCordonStatus(t.Context(), dc, "missing")
	require.True(t, apierrors.IsNotFound(err))
	_, err = provider.DeviceCordonStatus(t.Context(), &accelerator.DeviceCordonContext{}, node.Name)
	require.ErrorContains(t, err, "Kubernetes client")
}

func TestSetDeviceCordonsRechecksHAMiScope(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "worker",
		Labels:      map[string]string{NvidiaGPUDiscoveryLabelKey: "true", NvidiaGPUVirtualizationLabelKey: "false"},
		Annotations: map[string]string{deviceCordonAnnotation: "GPU-a"},
	}}
	dc := &accelerator.DeviceCordonContext{Client: fake.NewClientBuilder().WithObjects(node).Build()}
	provider := &GPUAcceleratorPlugin{}
	require.True(t, provider.MatchNode(node.Labels))
	_, err := provider.SetDeviceCordons(t.Context(), dc, node.Name, nil)
	require.ErrorIs(t, err, accelerator.ErrDeviceCordonUnavailable)
}
