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

func (provider *testCordonProvider) DeviceStatus(context.Context, *v1.Cluster) (map[string]accelerator.NodeDeviceStatus, error) {
	provider.reads++
	return provider.status, provider.readErr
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
			const worker = "worker"
			ctx := &ReconcileContext{Ctx: t.Context(), Cluster: &v1.Cluster{ID: 42}}
			snapshot := accelerator.NodeDeviceStatus{}
			if !test.replaced && !test.cleanup {
				snapshot.Devices = []string{"GPU-a"}
			}
			if test.configured != "" {
				snapshot.Configured = []string{test.configured}
			}
			if test.cached != "" {
				snapshot.Disabled = []string{test.cached}
			}
			targets := map[string]v1.ClusterNodeSpec{}
			if !test.restore {
				targets[worker] = v1.ClusterNodeSpec{Name: worker, CordonDevices: []string{"GPU-a"}}
			}
			provider := &testCordonProvider{status: map[string]accelerator.NodeDeviceStatus{worker: snapshot}}
			written := false
			provider.write = func(cluster *v1.Cluster, name string, ids []string) error {
				require.Same(t, ctx.Cluster, cluster)
				require.Equal(t, worker, name)
				require.Equal(t, targets[worker].CordonDevices, ids)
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
			require.Equal(t, 1, provider.reads)
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				require.False(t, manager.confirmed[worker])
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.pending, manager.pending)
			card := &v1.DeviceResource{UUID: "GPU-a", Health: true}
			manager.project(&v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
				worker: {Devices: []*v1.DeviceResource{card}},
			}})
			if test.cleanup {
				require.Nil(t, card.Usable)
			} else {
				require.Equal(t, !test.pending, manager.confirmed[worker])
				require.NotNil(t, card.Usable)
				require.Equal(t, test.cached == "", *card.Usable)
			}
		})
	}
}

func TestDeviceManagerProviderSelection(t *testing.T) {
	ctx := &ReconcileContext{Ctx: t.Context(), Cluster: &v1.Cluster{ID: 42}}
	target := map[string]v1.ClusterNodeSpec{"worker": {Name: "worker", CordonDevices: []string{"GPU-a"}}}
	managed := map[string]accelerator.NodeDeviceStatus{"worker": {Devices: []string{"GPU-a"}, Configured: []string{"GPU-a"}, Disabled: []string{"GPU-a"}}}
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
			err := manager.sync(ctx, target, false)
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
				require.False(t, manager.confirmed["worker"])
				return
			}
			require.NoError(t, err)
			require.True(t, manager.confirmed["worker"])
		})
	}
}
