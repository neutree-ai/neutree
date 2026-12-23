package cluster

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type testCordonProvider struct {
	plugin.GPUAcceleratorPlugin
	status map[string]accelerator.NodeDeviceStatus
	reads  int
	write  func(*v1.Cluster, string, []string) error
}

func (provider *testCordonProvider) DeviceStatus(context.Context, *v1.Cluster) (map[string]accelerator.NodeDeviceStatus, error) {
	provider.reads++
	return provider.status, nil
}

func (provider *testCordonProvider) SetDeviceCordons(_ context.Context, cluster *v1.Cluster, node string, ids []string) error {
	return provider.write(cluster, node, ids)
}

func TestDeviceManagerSync(t *testing.T) {
	for _, test := range []struct {
		name, configured, cached, failure          string
		replaced, restore, cleanup, write, pending bool
	}{
		{name: "submit", write: true, pending: true},
		{name: "cache behind", configured: "GPU-a", pending: true},
		{name: "confirmed", configured: "GPU-a", cached: "GPU-a"},
		{name: "restore pending", restore: true, cached: "GPU-a", pending: true},
		{name: "cleanup without scheduler", cleanup: true, restore: true, configured: "GPU-a", write: true},
		{name: "replacement node", replaced: true, failure: "not registered"},
		{name: "write denied", write: true, failure: "permission denied"},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := newNode("worker", true, nil, map[string]string{plugin.NvidiaGPUVirtualizationLabelKey: "true"})
			node.UID = "node-1"
			node.Annotations = map[string]string{"hami.io/device-cordon": test.configured}
			ctx := &ReconcileContext{Ctx: t.Context(), Cluster: &v1.Cluster{ID: 42},
				ctrClient: fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(node).Build()}
			snapshot := accelerator.NodeDeviceStatus{UID: "node-1", Devices: []string{"GPU-a"}}
			if test.replaced {
				snapshot.UID = "node-old"
			}
			if test.cached != "" {
				snapshot.Disabled = []string{test.cached}
			}
			targets := map[string]v1.ClusterNodeSpec{}
			if !test.restore {
				targets[node.Name] = v1.ClusterNodeSpec{Name: node.Name, CordonDevices: []string{"GPU-a"}}
			}
			provider := &testCordonProvider{status: map[string]accelerator.NodeDeviceStatus{node.Name: snapshot}}
			written := false
			provider.write = func(cluster *v1.Cluster, name string, ids []string) error {
				require.Same(t, ctx.Cluster, cluster)
				require.Equal(t, node.Name, name)
				require.Equal(t, targets[node.Name].CordonDevices, ids)
				written = true
				if test.failure != "" {
					return errors.New(test.failure)
				}
				return nil
			}
			manager := newDeviceManager(nil)
			manager.providers = []accelerator.DeviceCordon{provider}
			err := manager.sync(ctx, targets, test.cleanup)
			require.Equal(t, test.write, written)
			if test.cleanup {
				require.Zero(t, provider.reads)
			} else {
				require.Equal(t, 1, provider.reads)
			}
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				require.False(t, manager.confirmed[node.Name])
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.pending, manager.pending)
			card := &v1.DeviceResource{UUID: "GPU-a", Health: true}
			manager.project(&v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
				node.Name: {Devices: []*v1.DeviceResource{card}},
			}})
			if test.cleanup {
				require.Nil(t, card.Usable)
			} else {
				require.Equal(t, !test.pending, manager.confirmed[node.Name])
				require.NotNil(t, card.Usable)
				require.Equal(t, test.cached == "", *card.Usable)
			}
		})
	}
}
