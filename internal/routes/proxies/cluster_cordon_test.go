package proxies

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
)

func TestDeviceCordonCapabilitiesForMultipleNodes(t *testing.T) {
	manager := accelerator.NewManager()
	spec := &v1.ClusterSpec{
		Type: v1.KubernetesClusterType, Version: "v1.4.0",
		AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
		Nodes: []v1.ClusterNodeSpec{
			{Name: "first", CordonDevices: []string{"GPU-a"}},
			{Name: "second", CordonDevices: []string{"GPU-b"}},
		},
	}
	nodes := make(map[string]*v1.NodeResourceStatus)
	for _, nodeSpec := range spec.Nodes {
		node := &v1.NodeResourceStatus{Devices: []*v1.DeviceResource{{UUID: nodeSpec.CordonDevices[0], Unschedulable: ptr.To(false)}}}
		node.Allocatable = &v1.ResourceInfo{AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{v1.AcceleratorTypeNVIDIAGPU: {}}}
		nodes[nodeSpec.Name] = node
	}
	nodes["second"].Devices[0].Unschedulable = nil
	previous := *spec
	previous.Nodes = nil
	current := &v1.Cluster{
		Spec:   &previous,
		Status: &v1.ClusterStatus{Version: spec.Version, ResourceInfo: &v1.ClusterResources{NodeResources: nodes}},
	}
	require.ErrorContains(t, validateClusterCordons(manager, current, spec), "unavailable on node second")
}

func TestNewDeviceCordonsCheckCompatibilityAndAllowRemoval(t *testing.T) {
	manager := accelerator.NewManager()
	for _, test := range []struct {
		name     string
		resource v1.AcceleratorType
		version  string
		observed *bool
		wantErr  string
	}{
		{name: "unsupported accelerator", resource: v1.AcceleratorTypeAMDGPU, version: "v1.4.0", wantErr: "amd_gpu"},
		{name: "upgrade has not finished", resource: v1.AcceleratorTypeNVIDIAGPU, version: "v1.3.0", wantErr: "cluster version"},
		{name: "reported schedulable device", resource: v1.AcceleratorTypeNVIDIAGPU, version: "v1.4.0", observed: ptr.To(false)},
	} {
		t.Run(test.name, func(t *testing.T) {
			node := &v1.NodeResourceStatus{Devices: []*v1.DeviceResource{{UUID: "GPU-a", Unschedulable: test.observed}}}
			node.Allocatable = &v1.ResourceInfo{AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{test.resource: {}}}
			previous := &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.4.0", AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true}}
			resources := &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{"worker": node}}
			current := &v1.Cluster{Spec: previous, Status: &v1.ClusterStatus{Version: test.version, ResourceInfo: resources}}
			next := *previous
			next.Nodes = []v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"GPU-a"}}}
			err := validateClusterCordons(manager, current, &next)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}

	t.Run("withdraw a missing GPU while retaining another restriction", func(t *testing.T) {
		previous := &v1.ClusterSpec{
			Type: v1.KubernetesClusterType, Version: "v1.4.0",
			AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
			Nodes:                     []v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"GPU-a", "GPU-b"}}},
		}
		next := *previous
		next.Nodes = []v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"GPU-a"}}}
		current := &v1.Cluster{Spec: previous, Status: &v1.ClusterStatus{Version: previous.Version, ResourceInfo: &v1.ClusterResources{}}}
		require.NoError(t, validateClusterCordons(manager, current, &next))
	})
}

func TestNewDeviceCordonsRequireDiscoveredNode(t *testing.T) {
	manager := accelerator.NewManager()
	spec := &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.4.0",
		AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
		Nodes:                     []v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"GPU-a"}}}}
	require.ErrorContains(t, validateClusterCordons(manager, nil, spec), "discovery")
	current := &v1.Cluster{Spec: &v1.ClusterSpec{}, Status: &v1.ClusterStatus{Version: spec.Version}}
	require.ErrorContains(t, validateClusterCordons(manager, current, spec), "discovery")
	current.Status.ResourceInfo = &v1.ClusterResources{}
	require.ErrorContains(t, validateClusterCordons(manager, current, spec), "worker")
	current.Status.ResourceInfo.NodeResources = map[string]*v1.NodeResourceStatus{"worker": {ResourceStatus: v1.ResourceStatus{Allocatable: &v1.ResourceInfo{CPU: 4}}}}
	require.ErrorContains(t, validateClusterCordons(manager, current, spec), "worker")
}

func TestValidateClusterCordons(t *testing.T) {
	manager := accelerator.NewManager()
	spec := &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.3.0",
		Nodes: []v1.ClusterNodeSpec{{Name: "worker", Disable: true}}}
	require.NoError(t, validateClusterCordons(manager, nil, spec))
	spec.Version = "v1.4.0"
	spec.Nodes[0].CordonDevices = []string{"uuid-0"}
	spec.AcceleratorVirtualization = &v1.AcceleratorVirtualizationSpec{Enabled: true}
	spec.Nodes = append(spec.Nodes, v1.ClusterNodeSpec{Name: "second", CordonDevices: []string{"uuid-0"}})
	spec.Nodes[1].CordonDevices = []string{"uuid-0,uuid-1"}
	require.ErrorContains(t, validateClusterCordons(manager, nil, spec), "device ID")
	spec.Nodes[1].Name = "worker"
	require.ErrorContains(t, validateClusterNodePolicies(manager, nil, spec), "unique")
	spec.Type = v1.SSHClusterType
	require.ErrorContains(t, validateClusterNodePolicies(manager, nil, spec), "only supported on Kubernetes clusters")
}
