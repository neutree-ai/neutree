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
		Annotations: map[string]string{
			"hami.io/device-cordon":          " GPU-a, ,GPU-b,",
			"neutree.ai/accelerator-devices": "invalid",
		},
	}}
	dc := &accelerator.DeviceCordonContext{Client: fake.NewClientBuilder().WithObjects(node).Build()}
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
}
