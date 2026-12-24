package cluster

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type testCordonProvider struct {
	status  map[string]accelerator.NodeDeviceStatus
	readErr error
	reads   int
	write   func(*v1.Cluster, string, []string) error
}

func (*testCordonProvider) Capabilities() accelerator.Capabilities {
	return accelerator.Capabilities{accelerator.FeatureDeviceCordon: {
		ClusterTypes: []string{v1.KubernetesClusterType}, ClusterVersion: ">1.3.0", RequiresVirtualization: true,
	}}
}

func cordonTestCluster() *v1.Cluster {
	return &v1.Cluster{
		Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType,
			AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}},
		Status: &v1.ClusterStatus{Version: "v1.4.0"},
	}
}

func (provider *testCordonProvider) DeviceStatus(context.Context, *v1.Cluster) (map[string]accelerator.NodeDeviceStatus, error) {
	provider.reads++
	return provider.status, provider.readErr
}

func (provider *testCordonProvider) SetDeviceCordons(_ context.Context, cluster *v1.Cluster, node string, ids []string) error {
	return provider.write(cluster, node, ids)
}

func TestDeviceManagerSync(t *testing.T) {
	for _, test := range []struct {
		name, disabled, failure                    string
		replaced, restore, cleanup, write, pending bool
	}{
		{name: "submit", write: true, pending: true},
		{name: "confirmed", disabled: "GPU-a"},
		{name: "restore pending", restore: true, disabled: "GPU-a", write: true, pending: true},
		{name: "cleanup without inventory", cleanup: true, restore: true, disabled: "GPU-a", write: true},
		{name: "replacement node", replaced: true, failure: "missing"},
		{name: "no inventory or policy", replaced: true, restore: true},
		{name: "write denied", write: true, failure: "permission denied"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const worker = "worker"
			ctx := &ReconcileContext{Ctx: t.Context(), Cluster: cordonTestCluster()}
			snapshot := accelerator.NodeDeviceStatus{}
			if !test.replaced && !test.cleanup {
				snapshot.Devices = []string{"GPU-a"}
			}
			if test.disabled != "" {
				snapshot.Disabled = []string{test.disabled}
			}
			targets := map[string][]string{}
			if !test.restore {
				targets[worker] = []string{"GPU-a"}
			}
			provider := &testCordonProvider{status: map[string]accelerator.NodeDeviceStatus{worker: snapshot}}
			written := false
			provider.write = func(cluster *v1.Cluster, name string, ids []string) error {
				require.Same(t, ctx.Cluster, cluster)
				require.Equal(t, worker, name)
				require.Equal(t, targets[worker], ids)
				written = true
				if test.failure != "" {
					return errors.New(test.failure)
				}
				return nil
			}
			manager := newDeviceManager(nil)
			manager.providers = []accelerator.DeviceCordon{provider}
			if test.cleanup {
				targets = nil
				ctx.Cluster.Spec.AcceleratorVirtualization.Enabled = false
			}
			err := manager.sync(ctx, targets)
			require.Equal(t, test.write, written)
			require.Equal(t, 1, provider.reads)
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				require.False(t, manager.pending)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.pending, manager.pending)
			card := &v1.DeviceResource{UUID: "GPU-a", Health: true}
			manager.project(&v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
				worker: {Devices: []*v1.DeviceResource{card}},
			}})
			if test.cleanup || test.replaced {
				require.Nil(t, card.Usable)
			} else {
				require.NotNil(t, card.Usable)
				require.Equal(t, test.disabled == "", *card.Usable)
			}
		})
	}
}

func TestDeviceManagerProviderSelection(t *testing.T) {
	ctx := &ReconcileContext{Ctx: t.Context(), Cluster: cordonTestCluster()}
	target := map[string][]string{"worker": {"GPU-a"}}
	managed := map[string]accelerator.NodeDeviceStatus{"worker": {Devices: []string{"GPU-a"}, Disabled: []string{"GPU-a"}}}
	for _, test := range []struct {
		name      string
		providers []accelerator.DeviceCordon
		failure   string
	}{
		{"no provider", nil, "no device scheduling provider"},
		{"discovery failed", []accelerator.DeviceCordon{&testCordonProvider{readErr: errors.New("list denied")}}, "list denied"},
		{"single owner", []accelerator.DeviceCordon{&testCordonProvider{}, &testCordonProvider{status: managed}}, ""},
		{"ambiguous", []accelerator.DeviceCordon{&testCordonProvider{status: managed}, &testCordonProvider{status: managed}}, "multiple accelerator plugins"},
	} {
		t.Run(test.name, func(t *testing.T) {
			manager := newDeviceManager(nil)
			manager.providers = test.providers
			err := manager.sync(ctx, target)
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				return
			}
			require.NoError(t, err)
			require.False(t, manager.pending)
			require.Equal(t, managed, manager.observed)
		})
	}
}
