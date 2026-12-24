package cluster

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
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

func TestDeviceManagerMatchesEachNode(t *testing.T) {
	first := &testCordonProvider{name: "first", disabled: []string{"GPU-a"}}
	second := &testCordonProvider{name: "second"}
	manager := &deviceManager{plugins: []accelerator.Plugin{first, second, &unsupportedNodePlugin{}, &plugin.GPUAcceleratorPlugin{}}}
	unmanaged := map[string]string{plugin.NvidiaGPUDiscoveryLabelKey: plugin.NvidiaGPUDiscoveryLabelValue}
	for _, test := range []struct {
		name    string
		labels  map[string]string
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
	} {
		t.Run(test.name, func(t *testing.T) {
			node := newNode("worker", true, nil, test.labels)
			dc := &accelerator.DeviceCordonContext{Cluster: cordonTestCluster()}
			card := &v1.DeviceResource{UUID: "GPU-a"}
			err := manager.syncNode(t.Context(), dc, nil, node, []*v1.DeviceResource{card}, test.desired)
			if test.failure != "" {
				require.ErrorContains(t, err, test.failure)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.usable, card.Usable)
		})
	}
}
