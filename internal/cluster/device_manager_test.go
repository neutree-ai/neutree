package cluster

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/neutree-ai/neutree/api/v1"
	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type testCordonProvider struct {
	plugin.GPUAcceleratorPlugin
	name     string
	disabled []string
	readErr  error
	write    func(string, []string) error
}

func (provider *testCordonProvider) Resource() string { return provider.name }

func (provider *testCordonProvider) MatchNode(labels map[string]string) bool {
	return labels[provider.name] == "true"
}

func (provider *testCordonProvider) DeviceCordonStatus(context.Context, *accelerator.DeviceCordonContext, string) ([]string, error) {
	return provider.disabled, provider.readErr
}

func (provider *testCordonProvider) SetDeviceCordons(_ context.Context, _ *accelerator.DeviceCordonContext, name string, ids []string) ([]string, error) {
	if err := provider.write(name, ids); err != nil {
		return nil, err
	}

	provider.disabled = ids

	return ids, nil
}

func cordonTestCluster() *v1.Cluster {
	return &v1.Cluster{
		Spec: &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.4.0",
			AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}},
		Status: &v1.ClusterStatus{Version: "v1.4.0", Initialized: true},
	}
}

func TestDeviceManagerIgnoresRemovedCordonsWhenVirtualizationIsOff(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Spec.AcceleratorVirtualization.Enabled = false
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"removed"}}}
	node := newNode("worker", true, nil, map[string]string{"gpu": "true"})
	rc := &ReconcileContext{Ctx: t.Context(), Cluster: cluster}
	manager := deviceManager{plugins: []accelerator.DeviceCordon{&testCordonProvider{name: "gpu"}}}
	resources := map[string]*v1.NodeResourceStatus{"worker": {Devices: []*v1.DeviceResource{{UUID: "present"}}}}
	status, err := manager.Sync(rc, []corev1.Node{*node}, resources)
	require.NoError(t, err)
	require.Empty(t, status)
}

func TestDeviceManagerSkipsUnrelatedCordonReads(t *testing.T) {
	for _, test := range []struct {
		name      string
		version   string
		discovery bool
		inventory bool
	}{
		{name: "running cluster predates device cordons", version: "v1.3.0", discovery: true, inventory: true},
		{name: "CPU node without previous cordons", version: "v1.4.0"},
		{name: "unmatched device inventory", version: "v1.4.0", inventory: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cluster := cordonTestCluster()
			cluster.Status.Version = test.version
			node := newNode("worker", true, nil, nil)
			resource := &v1.NodeResourceStatus{}
			if test.discovery {
				node.Labels = map[string]string{"gpu": "true"}
			}
			if test.inventory {
				resource.Devices = []*v1.DeviceResource{{UUID: "GPU-a"}}
			}

			provider := &testCordonProvider{name: "gpu", readErr: errors.New("unexpected device cordon read")}
			manager := deviceManager{plugins: []accelerator.DeviceCordon{provider}}
			rc := &ReconcileContext{Ctx: t.Context(), Cluster: cluster}
			resources := map[string]*v1.NodeResourceStatus{node.Name: resource}
			status, err := manager.Sync(rc, []corev1.Node{*node}, resources)
			require.NoError(t, err)
			require.Empty(t, status)
			if test.discovery {
				require.NoError(t, manager.Cleanup(rc, []corev1.Node{*node}))
			}
		})
	}
}

func TestDeviceManagerMatchesEachNode(t *testing.T) {
	unmanaged := map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: plugin.NvidiaGPUDiscoveryLabelValue}
	for _, test := range []struct {
		name     string
		labels   map[string]string
		desired  []string
		disabled *bool
		failure  string
	}{
		{name: "first", labels: map[string]string{"first": "true"}, desired: []string{"GPU-a"}, disabled: ptr.To(true)},
		{name: "second", labels: map[string]string{"second": "true"}, disabled: ptr.To(false)},
		{name: "unmanaged NVIDIA node", labels: unmanaged},
		{name: "unmanaged NVIDIA target", labels: unmanaged, desired: []string{"GPU-a"}, failure: "not enabled"},
		{name: "ambiguous", labels: map[string]string{"first": "true", "second": "true"}, desired: []string{"GPU-a"}, failure: "multiple accelerator plugins"},
		{name: "missing device", labels: map[string]string{"first": "true"}, desired: []string{"GPU-a", "GPU-b"}, disabled: ptr.To(true)},
	} {
		t.Run(test.name, func(t *testing.T) {
			first := &testCordonProvider{name: "first"}
			if first.MatchNode(test.labels) {
				first.disabled = []string{"GPU-a"}
			}
			second := &testCordonProvider{name: "second"}
			registry, err := internalaccelerator.NewManagerWithPlugins(first, second)
			require.NoError(t, err)
			manager := newDeviceManager(registry)
			node := newNode("worker", true, nil, test.labels)
			cluster := cordonTestCluster()
			cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: node.Name, CordonDevices: test.desired}}
			rc := &ReconcileContext{Ctx: t.Context(), Cluster: cluster, ctrClient: fake.NewClientBuilder().WithObjects(node).Build()}
			card := &v1.DeviceResource{UUID: "GPU-a"}
			resource := &v1.NodeResourceStatus{Devices: []*v1.DeviceResource{card}}
			resources := map[string]*v1.NodeResourceStatus{node.Name: resource}
			result, err := manager.Sync(rc, []corev1.Node{*node}, resources)
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
			} else {
				require.NoError(t, err)
			}
			require.Nil(t, card.Unschedulable)
			status := result[node.Name]
			if test.disabled == nil {
				require.Nil(t, status)
			} else {
				require.NotNil(t, status)
				require.Equal(t, *test.disabled, status.Has(card.UUID))
			}
		})
	}
}
