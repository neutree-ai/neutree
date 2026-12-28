package cluster

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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
	manager := newDeviceManager(internalaccelerator.NewManager())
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
	manager := newDeviceManager(internalaccelerator.NewManager())
	resources := map[string]*v1.NodeResourceStatus{node.Name: {}}

	_, err := manager.Sync(rc, []corev1.Node{*node}, resources)
	require.ErrorContains(t, err, "waiting for device inventory on node worker")
	require.NoError(t, rc.ctrClient.Get(rc.Ctx, client.ObjectKeyFromObject(node), node))
	require.Equal(t, "GPU-a", node.Annotations["hami.io/device-cordon"])
}

func TestDeviceManagerSyncContinuesAfterNodeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		labels := map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: "true", plugin.NvidiaGPUVirtualizationLabelKey: "true"}
		first := newNode("worker-1", true, nil, labels)
		second := newNode("worker-2", true, nil, labels)
		var slowNode string
		writer := fake.NewClientBuilder().WithObjects(first, second).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if slowNode == "" {
					slowNode = key.Name
					<-ctx.Done()
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				return reader.Get(ctx, key, obj, opts...)
			},
		}).Build()
		rc := &ReconcileContext{Ctx: t.Context(), Cluster: cordonTestCluster(), ctrClient: writer}
		manager := newDeviceManager(internalaccelerator.NewManager())
		resources := map[string]*v1.NodeResourceStatus{
			first.Name:  {Devices: []*v1.DeviceResource{{UUID: "GPU-a"}}},
			second.Name: {Devices: []*v1.DeviceResource{{UUID: "GPU-b"}}},
		}
		observed, err := manager.Sync(rc, []corev1.Node{*first, *second}, resources)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, slowNode)
		expected := map[string]sets.Set[string]{first.Name: {}, second.Name: {}}
		delete(expected, slowNode)
		require.Equal(t, expected, observed)
	})
}
