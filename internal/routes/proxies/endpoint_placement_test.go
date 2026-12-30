package proxies

import (
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
)

func TestValidatePlacementSelectors(t *testing.T) {
	first := v1.DeviceSelector{Node: "worker-a", IDs: []string{"card-a"}}
	for _, test := range []struct {
		name      string
		placement v1.Placement
		wantErr   string
	}{
		{"invalid label", v1.Placement{NodeSelector: map[string]string{"bad key": "pool"}}, "invalid node label key"},
		{"native selector", v1.Placement{NodeSelector: map[string]string{"kubernetes.io/hostname": "worker"}}, "must not contain"},
		{"node without devices", v1.Placement{DeviceSelector: []v1.DeviceSelector{{Node: "worker-a"}}}, "at least one"},
		{"duplicate on node", v1.Placement{DeviceSelector: []v1.DeviceSelector{{Node: "worker-a", IDs: []string{"a", "a"}}}}, "duplicates device"},
		{"duplicate across nodes", v1.Placement{DeviceSelector: []v1.DeviceSelector{first, {Node: "worker-b", IDs: first.IDs}}}, "duplicates device"},
		{"duplicate node", v1.Placement{DeviceSelector: []v1.DeviceSelector{first, {Node: first.Node, IDs: []string{"card-b"}}}}, "duplicates node"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.ErrorContains(t, validatePlacementSelectors(&test.placement), test.wantErr)
		})
	}
}

func TestEndpointPlacementCandidates(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, nil)
	markClusterVGPUReady(cluster, "cluster-a", "team-a")
	cluster.Status.Version = "v1.4.0"
	disabled := true
	cluster.Status.ResourceInfo.NodeResources = map[string]*v1.NodeResourceStatus{
		"worker-a": {
			Labels: map[string]string{"team": "nlp", "zone": "west"},
			Devices: []*v1.DeviceResource{
				{UUID: "card-a", Product: "Tesla-T4"},
				{UUID: "card-c", Product: "Tesla-T4"},
			},
		},
		"worker-b": {
			Labels:        map[string]string{"team": "vision", "zone": "east", "dedicated": ""},
			Unschedulable: &disabled,
			Devices:       []*v1.DeviceResource{{UUID: "card-b", Product: "Tesla-T4", Unschedulable: &disabled}},
		},
	}
	manager := accelerator.NewManager()
	first := v1.DeviceSelector{Node: "worker-a", IDs: []string{"card-a"}}
	second := v1.DeviceSelector{Node: "worker-b", IDs: []string{"card-b"}}
	pair := v1.DeviceSelector{Node: "worker-a", IDs: []string{"card-a", "card-c"}}
	for _, test := range []struct {
		name     string
		selector map[string]string
		devices  []v1.DeviceSelector
		gpu      string
		wantErr  string
	}{
		{
			name:     "labels must match the same node",
			selector: map[string]string{"team": "nlp", "zone": "east"},
			wantErr:  "node_selector",
		},
		{
			name:     "missing key does not match an empty value",
			selector: map[string]string{"team": "nlp", "dedicated": ""},
			wantErr:  "node_selector",
		},
		{
			name:     "labels match a cordoned node",
			selector: map[string]string{"team": "vision", "dedicated": ""},
		},
		{
			name:     "matching node is outside the device pool",
			selector: map[string]string{"team": "vision"},
			devices:  []v1.DeviceSelector{first},
			gpu:      "1",
			wantErr:  "no selected device",
		},
		{
			name:     "one matching device node suffices even when cordoned",
			selector: map[string]string{"team": "vision", "zone": "east"},
			devices:  []v1.DeviceSelector{first, second},
			gpu:      "1",
		},
		{
			name:    "a replica cannot combine devices across nodes",
			devices: []v1.DeviceSelector{first, second},
			gpu:     "2",
			wantErr: "2 selected devices",
		},
		{
			name:     "only the non-matching node has enough selected devices",
			selector: map[string]string{"team": "vision"},
			devices:  []v1.DeviceSelector{pair, second},
			gpu:      "2",
			wantErr:  "2 selected devices",
		},
		{
			name:     "one matching node has exactly enough selected devices",
			selector: map[string]string{"team": "nlp"},
			devices:  []v1.DeviceSelector{second, pair},
			gpu:      "2",
		},
		{
			name:     "a match does not bypass remaining device checks",
			selector: map[string]string{"team": "nlp"},
			devices:  []v1.DeviceSelector{first, {Node: "worker-b", IDs: []string{"missing"}}},
			gpu:      "1",
			wantErr:  "missing",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeClusterStorage{clusters: []v1.Cluster{*cluster}}
			endpoint := &v1.Endpoint{
				Metadata: &v1.Metadata{Workspace: "team-a"},
				Spec:     &v1.EndpointSpec{Cluster: "cluster-a"},
			}
			if len(test.devices) > 0 {
				endpoint.Spec.Resources = vgpuResources(test.gpu, "Tesla-T4", nil)
			}
			endpoint.Spec.Placement = &v1.Placement{NodeSelector: test.selector, DeviceSelector: test.devices}
			err := validateEndpointPlacement(store, &endpointValidationInput{New: endpoint}, manager)
			if test.wantErr == "" {
				require.Nil(t, err)
				return
			}

			require.NotNil(t, err)
			require.Contains(t, err.Hint, test.wantErr)
		})
	}
}

func TestValidateDeviceReferences(t *testing.T) {
	inventory := &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
		"worker-a": {Devices: []*v1.DeviceResource{{UUID: "first", Product: "Tesla-T4"}}},
		"worker-b": {Devices: []*v1.DeviceResource{{UUID: "second", Product: "L20"}}},
	}}
	for _, test := range []struct {
		name    string
		node    string
		product string
		wantErr string
	}{
		{"wrong product", "worker-a", "L20", "no L20"},
		{"wrong node", "worker-b", "Tesla-T4", "worker-b"},
		{"unknown node", "missing", "Tesla-T4", "inventory"},
	} {
		t.Run(test.name, func(t *testing.T) {
			devices := []v1.DeviceSelector{{Node: test.node, IDs: []string{"first"}}}
			require.ErrorContains(t, validateDeviceReferences(inventory, devices, test.product), test.wantErr)
		})
	}
}

func TestWholeDevicePlacementRequiresVirtualization(t *testing.T) {
	cluster := clusterWithNVIDIAGPUProduct("Tesla-T4", 16384, []*v1.DeviceResource{healthyDevice("card-a", "Tesla-T4", 16384, 100)})
	cluster.Spec = &v1.ClusterSpec{
		Type:                      v1.KubernetesClusterType,
		AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: true},
	}
	cluster.Status.Version = "v1.3.0"
	spec := &v1.EndpointSpec{
		Resources: vgpuResources("1", "Tesla-T4", nil),
		Placement: &v1.Placement{DeviceSelector: []v1.DeviceSelector{{Node: "node-0", IDs: []string{"card-a"}}}},
	}
	manager := accelerator.NewManager()
	require.Nil(t, validateDeviceSelection(manager, cluster, spec))
	cluster.Spec.AcceleratorVirtualization.Enabled = false
	err := validateDeviceSelection(manager, cluster, spec)
	require.NotNil(t, err)
	require.Contains(t, err.Hint, "virtualization")
}

func TestStaticClusterRejectsPlacement(t *testing.T) {
	cluster := v1.Cluster{
		Metadata: &v1.Metadata{Name: "ray", Workspace: "default"},
		Spec:     &v1.ClusterSpec{Type: v1.SSHClusterType},
		Status:   &v1.ClusterStatus{Version: "v1.3.0"},
	}
	store := &fakeClusterStorage{clusters: []v1.Cluster{cluster}}
	spec := &v1.EndpointSpec{Cluster: "ray", Placement: &v1.Placement{NodeSelector: map[string]string{"pool": "inference"}}}
	input := &endpointValidationInput{New: &v1.Endpoint{Spec: spec}}
	err := validateEndpointPlacement(store, input, nil)
	require.NotNil(t, err)
	require.Contains(t, err.Hint, "Kubernetes")

	spec.Resources = vgpuResources("1", "Tesla-T4", nil)
	spec.Placement = &v1.Placement{DeviceSelector: []v1.DeviceSelector{{Node: "worker", IDs: []string{"card-a"}}}}
	err = validateEndpointPlacement(store, input, accelerator.NewManager())
	require.NotNil(t, err)
	require.Contains(t, err.Hint, "cluster type")
}

func TestEndpointPlacementWithoutInventory(t *testing.T) {
	manager := accelerator.NewManager()
	cluster := &v1.Cluster{Status: &v1.ClusterStatus{Version: "v1.3.0"}}
	markClusterVGPUReady(cluster, "cluster-a", "team-a")

	endpoint := func(replicas int, ids ...string) *v1.Endpoint {
		service := &v1.Endpoint{
			Metadata: &v1.Metadata{Name: "chat", Workspace: "team-a"},
			Spec: &v1.EndpointSpec{
				Cluster:   "cluster-a",
				Replicas:  v1.ReplicaSpec{Num: &replicas},
				Placement: &v1.Placement{NodeSelector: map[string]string{"team": "nlp"}},
			},
		}
		if len(ids) > 0 {
			service.Spec.Resources = vgpuResources("1", "Tesla-T4", nil)
			service.Spec.Placement.DeviceSelector = []v1.DeviceSelector{{Node: "worker", IDs: ids}}
		}
		return service
	}

	for _, test := range []struct {
		name      string
		current   *v1.Endpoint
		requested *v1.Endpoint
		skipCheck bool
	}{
		{"create with labels", nil, endpoint(1), false},
		{"pause with labels", endpoint(1), endpoint(0), true},
		{"resume with labels", endpoint(0), endpoint(1), true},
		{"pause with reordered devices", endpoint(1, "b", "a"), endpoint(0, "a", "b"), true},
		{"resume with reordered devices", endpoint(0, "b", "a"), endpoint(1, "a", "b"), true},
		{"scale up", endpoint(1, "a", "b"), endpoint(2, "a", "b"), false},
		{"change devices while pausing", endpoint(1, "a", "b"), endpoint(0, "a"), false},
		{"change devices while resuming", endpoint(0, "a", "b"), endpoint(1, "a"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &fakeClusterStorage{clusters: []v1.Cluster{*cluster}}
			input := &endpointValidationInput{Current: test.current, New: test.requested}
			err := validateEndpointPlacement(store, input, manager)
			if test.skipCheck {
				require.Nil(t, err)
				require.Zero(t, store.listCalls)
				return
			}

			require.NotNil(t, err)
			require.Contains(t, err.Hint, "inventory")
		})
	}
}
