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
}

func TestValidateClusterCordons(t *testing.T) {
	current := &v1.Cluster{Status: &v1.ClusterStatus{Version: "v1.4.0"}}
	spec := &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.4.0",
		Nodes: []v1.ClusterNodeSpec{{Name: "worker", Disable: true}}}
	require.NoError(t, validateClusterCordons(current, spec))
	spec.Nodes[0].CordonDevices = []string{"uuid-0"}
	require.ErrorContains(t, validateClusterCordons(current, spec), "virtualization")
	spec.AcceleratorVirtualization = &v1.AcceleratorVirtualizationSpec{Enabled: true}
	spec.Nodes = append(spec.Nodes, v1.ClusterNodeSpec{Name: "second", CordonDevices: []string{"uuid-0"}})
	require.NoError(t, validateClusterCordons(current, spec))
	spec.Nodes[1].CordonDevices = []string{"uuid-0,uuid-1"}
	require.ErrorContains(t, validateClusterCordons(current, spec), "device ID")
	spec.Nodes[1].Name = "worker"
	require.ErrorContains(t, validateClusterCordons(current, spec), "unique")
	spec.Nodes = spec.Nodes[:1]
	spec.Nodes[0].CordonDevices = nil
	spec.AcceleratorVirtualization.Enabled = false
	require.NoError(t, validateClusterCordons(current, spec))
	spec.Type = v1.SSHClusterType
	require.ErrorContains(t, validateClusterCordons(current, spec), "Kubernetes")
	spec.Type = v1.KubernetesClusterType
	current.Status.Version = "v1.3.0"
	require.ErrorContains(t, validateClusterCordons(current, spec), "greater than")
	spec.Nodes = nil
	require.NoError(t, validateClusterCordons(current, spec))
}
