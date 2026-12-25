package proxies

import (
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
)

func TestNewDeviceCordonsCheckCompatibilityAndAllowRemoval(t *testing.T) {
	manager := accelerator.NewManager()
	node := &v1.NodeResourceStatus{}
	node.Allocatable = &v1.ResourceInfo{AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{v1.AcceleratorTypeAMDGPU: {}}}
	current := &v1.Cluster{
		Spec:   &v1.ClusterSpec{Nodes: []v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"old", "second"}}}},
		Status: &v1.ClusterStatus{Version: "v1.4.0", ResourceInfo: &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{"worker": node}}},
	}
	spec := &v1.ClusterSpec{Type: "kubernetes", AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
		Nodes: []v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"old"}}}}
	require.NoError(t, validateNewDeviceCordons(manager, current, spec))
	spec.Nodes[0].CordonDevices = []string{"new"}
	require.ErrorContains(t, validateNewDeviceCordons(manager, current, spec), "amd_gpu")
	node.Allocatable.AcceleratorGroups = map[v1.AcceleratorType]*v1.AcceleratorGroup{v1.AcceleratorTypeNVIDIAGPU: {}}
	require.NoError(t, validateNewDeviceCordons(manager, current, spec))
	current.Status.Version = "v1.3.0"
	require.Error(t, validateNewDeviceCordons(manager, current, spec))
	spec.Nodes[0].CordonDevices = nil
	require.NoError(t, validateNewDeviceCordons(manager, current, spec))
}

func TestNewDeviceCordonsBeforeNodeDiscovery(t *testing.T) {
	manager := accelerator.NewManager()
	spec := &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.3.0",
		AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
		Nodes:                     []v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"GPU-a"}}}}
	require.Error(t, validateNewDeviceCordons(manager, nil, spec))
	spec.Version = "v1.3.1-0"
	require.NoError(t, validateNewDeviceCordons(manager, nil, spec))
	current := &v1.Cluster{Spec: &v1.ClusterSpec{}, Status: &v1.ClusterStatus{Version: "v1.3.0"}}
	require.Error(t, validateNewDeviceCordons(manager, current, spec))
	current.Status.Version = "v1.3.1-rc.1"
	require.NoError(t, validateNewDeviceCordons(manager, current, spec))
}

func TestValidateClusterCordons(t *testing.T) {
	spec := &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.3.0",
		Nodes: []v1.ClusterNodeSpec{{Name: "worker", Disable: true}}}
	require.NoError(t, validateClusterCordons(spec))
	spec.Nodes[0].CordonDevices = []string{"uuid-0"}
	require.ErrorContains(t, validateNewDeviceCordons(nil, nil, spec), "virtualization")
	spec.AcceleratorVirtualization = &v1.AcceleratorVirtualizationSpec{Enabled: true}
	spec.Nodes = append(spec.Nodes, v1.ClusterNodeSpec{Name: "second", CordonDevices: []string{"uuid-0"}})
	require.NoError(t, validateClusterCordons(spec))
	spec.Nodes[1].CordonDevices = []string{"uuid-0,uuid-1"}
	require.ErrorContains(t, validateClusterCordons(spec), "device ID")
	spec.Nodes[1].Name = "worker"
	require.ErrorContains(t, validateClusterCordons(spec), "unique")
	spec.Nodes = spec.Nodes[:1]
	spec.Nodes[0].CordonDevices = nil
	spec.AcceleratorVirtualization.Enabled = false
	require.NoError(t, validateClusterCordons(spec))
	spec.Type = v1.SSHClusterType
	require.ErrorContains(t, validateClusterCordons(spec), "only supported on Kubernetes clusters")
	spec.Nodes = nil
	require.NoError(t, validateClusterCordons(spec))
}
