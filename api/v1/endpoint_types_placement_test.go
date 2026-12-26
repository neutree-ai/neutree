package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeEndpointPlacement(t *testing.T) {
	for _, raw := range []string{`{}`, `{"node_selector":{},"device_selector":[]}`, `{"device_selector":null}`} {
		var spec EndpointSpec
		require.NoError(t, json.Unmarshal([]byte(`{"placement":`+raw+`}`), &spec))
		require.NoError(t, spec.NormalizePlacement())
		require.Nil(t, spec.Placement)
	}

	for _, raw := range []string{
		`{"node_selector":{"bad key":"pool"}}`,
		`{"device_selector":[{"node":"node-a"}]}`,
		`{"device_selector":[{"node":"node-a","ids":["a","a"]}]}`,
		`{"device_selector":[{"node":"node-a","ids":["a"]},{"node":"node-b","ids":["a"]}]}`,
		`{"device_selector":[{"node":"node-a","ids":["a"]},{"node":"node-a","ids":["b"]}]}`,
	} {
		var spec EndpointSpec
		require.NoError(t, json.Unmarshal([]byte(`{"placement":`+raw+`}`), &spec))
		require.Error(t, spec.NormalizePlacement(), raw)
	}

	var spec EndpointSpec
	require.Error(t, json.Unmarshal([]byte(`{"placement":{"node":"node-a"}}`), &spec))
	require.NoError(t, json.Unmarshal([]byte(`{"placement":{"node_selector":{"pool":"inference"},"device_selector":[
		{"node":"node-b","ids":["d","c"]},{"node":"node-a","ids":["b","a"]}]}}`), &spec))
	require.NoError(t, spec.NormalizePlacement())
	require.Equal(t, "inference", spec.Placement.NodeSelector["pool"])
	require.Equal(t, []DeviceSelector{{Node: "node-a", IDs: []string{"a", "b"}}, {Node: "node-b", IDs: []string{"c", "d"}}}, spec.Placement.DeviceSelector)
}

func TestEndpointDevicePoolCapacity(t *testing.T) {
	card := func(id string, memory int64) *DeviceResource {
		return &DeviceResource{UUID: id, Product: "L20", Health: true, Allocatable: &DeviceResourcePool{MemoryMiB: memory, CoreUnits: 100}, Available: &DeviceResourcePool{}}
	}
	inventory := &ClusterResources{NodeResources: map[string]*NodeResourceStatus{
		"node-a": {Devices: []*DeviceResource{card("a", 32768), card("b", 8192), card("c", 8192)}},
		"node-b": {Devices: []*DeviceResource{card("d", 32768)}},
	}}
	count, replicas := "2", 2
	cluster := &Cluster{Spec: &ClusterSpec{}, Status: &ClusterStatus{ResourceInfo: inventory}}
	spec := EndpointSpec{
		Resources: &ResourceSpec{GPU: &count, Accelerator: map[string]string{"type": "nvidia_gpu", "product": "L20"}},
		Replicas:  ReplicaSpec{Num: &replicas},
	}
	groups := []DeviceSelector{{Node: "node-a", IDs: []string{"a", "b", "c"}}, {Node: "node-b", IDs: []string{"d"}}}
	require.ErrorContains(t, spec.ValidateDevicePool(cluster, groups, true), "cannot fit")
	replicas = 1
	require.NoError(t, spec.ValidateDevicePool(cluster, groups, true))
	require.ErrorContains(t, spec.ValidateDevicePool(cluster, []DeviceSelector{{Node: "node-b", IDs: []string{"a"}}}, true), "no L20")

	blocked, usable := true, false
	node := inventory.NodeResources["node-a"]
	node.Unschedulable = &blocked
	require.ErrorContains(t, spec.ValidateDevicePool(cluster, groups, true), "cannot fit")
	node.Unschedulable = nil
	cluster.Spec.Nodes = []ClusterNodeSpec{{Name: "node-a", CordonDevices: []string{"a"}}}
	require.NoError(t, spec.ValidateDevicePool(cluster, groups, true))
	node.Devices[1].Usable = &usable
	require.ErrorContains(t, spec.ValidateDevicePool(cluster, groups, true), "cannot fit")
	require.NoError(t, spec.ValidateDevicePool(cluster, groups, false))
	node.Devices[1].Usable = nil
	cluster.Spec.Nodes = nil

	spec.Resources.Accelerator[AcceleratorVirtualizationMemoryMiBKey] = "8192"
	spec.Resources.Accelerator[AcceleratorVirtualizationCorePercentKey] = "50"
	replicas = 2
	require.NoError(t, spec.ValidateDevicePool(cluster, groups, true))
	replicas = 3
	require.Error(t, spec.ValidateDevicePool(cluster, groups, true))
	delete(spec.Resources.Accelerator, AcceleratorVirtualizationCorePercentKey)
	require.Error(t, spec.ValidateDevicePool(cluster, groups, true))
}
