package cluster

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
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

func (provider *testCordonProvider) DeviceCordonStatus(_ *accelerator.DeviceCordonContext, _ string, labels, _ map[string]string) ([]string, error) {
	if !provider.MatchNode(labels) {
		return nil, accelerator.ErrDeviceCordonUnavailable
	}

	return provider.disabled, provider.readErr
}

func (provider *testCordonProvider) SetDeviceCordons(_ context.Context, _ *accelerator.DeviceCordonContext, name string, ids []string, _ client.Client) ([]string, error) {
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

type unsupportedNodePlugin struct{ plugin.AMDGPUAcceleratorPlugin }

func (*unsupportedNodePlugin) MatchNode(labels map[string]string) bool {
	return labels["amd"] == "true"
}

func TestDeviceManagerIgnoresRemovedCordonsWhenVirtualizationIsOff(t *testing.T) {
	cluster := cordonTestCluster()
	cluster.Spec.AcceleratorVirtualization.Enabled = false
	cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"removed"}}}
	node := newNodeWithAnnotations("worker", true, nil, map[string]string{"gpu": "true"}, map[string]string{
		resourceparser.NeutreeAcceleratorDevicesAnnotation: `[{"uuid":"present"}]`,
	})
	rc := &ReconcileContext{Ctx: t.Context(), Cluster: cluster}
	manager := deviceManager{plugins: []accelerator.Plugin{&testCordonProvider{name: "gpu"}}}
	resources := map[string]*v1.NodeResourceStatus{"worker": {Devices: []*v1.DeviceResource{{UUID: "present"}}}}
	status, err := manager.Sync(rc, []corev1.Node{*node}, resources)
	require.NoError(t, err)
	require.True(t, status[node.Name].present.Has("present"))
	require.Nil(t, status[node.Name].disabled)
}

func TestDeviceManagerMatchesEachNode(t *testing.T) {
	first := &testCordonProvider{name: "first", disabled: []string{"GPU-a"}}
	second := &testCordonProvider{name: "second"}
	manager := &deviceManager{plugins: []accelerator.Plugin{first, second, &unsupportedNodePlugin{}, &plugin.GPUAcceleratorPlugin{}}}
	unmanaged := map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: plugin.NvidiaGPUDiscoveryLabelValue}
	for _, test := range []struct {
		name    string
		labels  map[string]string
		report  string
		desired []string
		usable  *bool
		failure string
	}{
		{name: "first", labels: map[string]string{"first": "true"}, desired: []string{"GPU-a"}, usable: ptr.To(false)},
		{name: "second", labels: map[string]string{"second": "true"}, usable: ptr.To(true)},
		{name: "cpu"},
		{name: "unmanaged NVIDIA node", labels: unmanaged},
		{name: "unmanaged NVIDIA target", labels: unmanaged, desired: []string{"GPU-a"}, failure: "not enabled"},
		{name: "unsupported without policy", labels: map[string]string{"amd": "true"}},
		{name: "unsupported target", labels: map[string]string{"amd": "true"}, desired: []string{"GPU-a"}, failure: "amd_gpu"},
		{name: "no matching plugin", desired: []string{"GPU-a"}, failure: "no accelerator plugin"},
		{name: "ambiguous", labels: map[string]string{"first": "true", "second": "true"}, desired: []string{"GPU-a"}, failure: "multiple accelerator plugins"},
		{name: "missing device", labels: map[string]string{"first": "true"}, desired: []string{"GPU-a", "GPU-b"}, usable: ptr.To(false)},
		{
			name: "same node name with replacement GPU", labels: map[string]string{"second": "true"},
			report: `[{"uuid":"GPU-b"}]`, desired: []string{"GPU-a"}, failure: "inventory changed",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := test.report
			if report == "" {
				report = `[{"uuid":"GPU-a"}]`
			}
			node := newNodeWithAnnotations("worker", true, nil, test.labels, map[string]string{
				resourceparser.NeutreeAcceleratorDevicesAnnotation: report,
			})
			cluster := cordonTestCluster()
			cluster.Spec.Nodes = []v1.ClusterNodeSpec{{Name: node.Name, CordonDevices: test.desired}}
			rc := &ReconcileContext{Ctx: t.Context(), Cluster: cluster}
			card := &v1.DeviceResource{UUID: "GPU-a"}
			resource := &v1.NodeResourceStatus{Devices: []*v1.DeviceResource{card}}
			result, err := manager.Sync(rc, []corev1.Node{*node}, map[string]*v1.NodeResourceStatus{node.Name: resource})
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
			} else {
				require.NoError(t, err)
			}
			require.Nil(t, card.Usable)
			status := result[node.Name]
			require.Equal(t, test.report != "", status.inventoryUnavailable)
			if test.usable == nil {
				require.Nil(t, status.disabled)
			} else {
				require.True(t, status.present.Has(card.UUID))
				require.NotNil(t, status.disabled)
				require.Equal(t, *test.usable, !status.disabled.Has(card.UUID))
			}
		})
	}
}
