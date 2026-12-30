package cluster

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1 "github.com/neutree-ai/neutree/api/v1"
	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
)

func cordonTestCluster() *v1.Cluster {
	return &v1.Cluster{
		Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.4.0",
			AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}},
		Status: &v1.ClusterStatus{Version: "v1.4.0", Initialized: true},
	}
}

func TestDeviceManagerReleasesCordonsWithoutInventory(t *testing.T) {
	missing := cordonWorker("missing")
	delete(missing.Annotations, resourceparser.NeutreeAcceleratorDevicesAnnotation)
	missing.Annotations["hami.io/device-cordon"] = "GPU-a"
	malformed := cordonWorker("malformed")
	malformed.Annotations[resourceparser.NeutreeAcceleratorDevicesAnnotation] = `[{"uuid":"GPU-b"},{}]`
	malformed.Annotations["hami.io/device-cordon"] = "GPU-a"
	writer := fake.NewClientBuilder().WithObjects(missing, malformed).Build()
	rc := &ReconcileContext{Ctx: t.Context(), Cluster: cordonTestCluster(), ctrClient: writer}
	manager := newDeviceManager(internalaccelerator.NewManager())

	rc.Cluster.Spec.Nodes = []v1.ClusterNodeSpec{
		{Name: missing.Name, CordonDevices: []string{"GPU-a"}},
		{Name: malformed.Name, CordonDevices: []string{"GPU-a"}},
	}
	nodes := []corev1.Node{*missing, *malformed}
	err := manager.Sync(rc, nodes)
	require.ErrorContains(t, err, "waiting for Node Agent to report accelerator devices on node missing")
	require.ErrorContains(t, err, "read device inventory on node malformed")
	for _, node := range []*corev1.Node{missing, malformed} {
		require.NoError(t, writer.Get(rc.Ctx, client.ObjectKeyFromObject(node), node))
		require.Equal(t, "GPU-a", node.Annotations["hami.io/device-cordon"])
	}

	rc.Cluster.Spec.Nodes = nil
	require.NoError(t, manager.Sync(rc, nodes))
	for _, node := range []*corev1.Node{missing, malformed} {
		require.NoError(t, writer.Get(rc.Ctx, client.ObjectKeyFromObject(node), node))
		require.NotContains(t, node.Annotations, "hami.io/device-cordon")
	}
}

func TestDeviceManagerSyncContinuesAfterNodeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := cordonWorker("worker-1")
		second := cordonWorker("worker-2")
		writer := fake.NewClientBuilder().WithObjects(first, second).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, reader client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if key.Name == first.Name {
					<-ctx.Done()
					return ctx.Err()
				}
				return reader.Get(ctx, key, obj, opts...)
			},
		}).Build()
		rc := &ReconcileContext{Ctx: t.Context(), Cluster: cordonTestCluster(), ctrClient: writer}
		manager := newDeviceManager(internalaccelerator.NewManager())
		rc.Cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: second.Name, CordonDevices: []string{"GPU-a"}}}
		err := manager.Sync(rc, []corev1.Node{*first, *second})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, first.Name)
		require.NoError(t, writer.Get(rc.Ctx, client.ObjectKeyFromObject(second), second))
		require.Equal(t, "GPU-a", second.Annotations["hami.io/device-cordon"])
	})
}
