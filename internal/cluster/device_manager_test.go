package cluster

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/neutree-ai/neutree/api/v1"
	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

func cordonTestCluster() *v1.Cluster {
	return &v1.Cluster{
		Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.4.0",
			AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}},
		Status: &v1.ClusterStatus{Version: "v1.4.0", Initialized: true},
	}
}

func TestDeviceManagerOutsideHAMiScope(t *testing.T) {
	cluster := cordonTestCluster()
	node := newNode("worker", true, nil, map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: plugin.NvidiaGPUDiscoveryLabelValue})
	rc := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: fake.NewClientBuilder().WithObjects(node).Build()}
	manager := registeredDevicePlugins(internalaccelerator.NewManager())
	nodes := []corev1.Node{*node}
	resources := map[string]*v1.NodeResourceStatus{node.Name: {Devices: []*v1.DeviceResource{{UUID: "GPU-a"}}}}

	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: node.Name, CordonDevices: []string{"GPU-a"}}}
	_, err := manager.Sync(rc, nodes, resources)
	require.ErrorIs(t, err, accelerator.ErrDeviceCordonUnavailable)

	cluster.Spec.Nodes = nil
	status, err := manager.Sync(rc, nodes, resources)
	require.NoError(t, err)
	require.Contains(t, status, node.Name)
	require.Nil(t, status[node.Name])
}

func TestDeviceManagerWaitsForInventoryAfterGPUDiscovery(t *testing.T) {
	node := newNodeWithAnnotations("worker", true, nil, map[string]string{
		plugin.NvidiaGPUDiscoveryLabelKey:      plugin.NvidiaGPUDiscoveryLabelValue,
		plugin.NvidiaGPUVirtualizationLabelKey: "true",
	}, map[string]string{"hami.io/device-cordon": "GPU-a"})
	rc := &ReconcileContext{Ctx: t.Context(), Cluster: cordonTestCluster(), ctrClient: fake.NewClientBuilder().WithObjects(node).Build()}
	manager := registeredDevicePlugins(internalaccelerator.NewManager())
	resources := map[string]*v1.NodeResourceStatus{node.Name: {}}

	_, err := manager.Sync(rc, []corev1.Node{*node}, resources)
	require.ErrorContains(t, err, "waiting for device inventory on node worker")
	require.NoError(t, rc.ctrClient.Get(rc.Ctx, client.ObjectKeyFromObject(node), node))
	require.Equal(t, "GPU-a", node.Annotations["hami.io/device-cordon"])
}
