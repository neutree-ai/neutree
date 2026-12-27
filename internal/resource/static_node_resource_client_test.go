package resource

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
	dashboardmocks "github.com/neutree-ai/neutree/internal/ray/dashboard/mocks"
	"github.com/neutree-ai/neutree/pkg/storage"
)

type staticNodeBaseClient struct {
	nodes []ResourceNode
	err   error
}

func (c staticNodeBaseClient) ListNodes(context.Context, *v1.Cluster) ([]ResourceNode, error) {
	if c.err != nil {
		return nil, c.err
	}

	return c.nodes, nil
}

func (c staticNodeBaseClient) ListEndpointInstances(context.Context, *v1.Cluster, *v1.Endpoint) ([]EndpointInstanceResource, error) {
	return nil, nil
}

type fakeStaticNodeLister struct {
	nodes  []v1.StaticNode
	err    error
	option storage.ListOption
}

func (l *fakeStaticNodeLister) ListStaticNode(option storage.ListOption) ([]v1.StaticNode, error) {
	l.option = option
	if l.err != nil {
		return nil, l.err
	}

	return l.nodes, nil
}

func newStaticNodeResourceClientForTest(
	nodes []*v1.StaticNode,
	baseClient ResourceClient,
) *StaticNodeResourceClient {
	_, lister := staticNodeClusterAndListerForTest(nodes)

	return NewStaticNodeClusterResourceClient(lister, baseClient)
}

func staticNodeClusterAndListerForTest(nodes []*v1.StaticNode) (*v1.Cluster, *fakeStaticNodeLister) {
	const (
		workspace = "default"
		cluster   = "static-cluster"
	)

	items := make([]v1.StaticNode, 0, len(nodes))
	for _, node := range nodes {
		if node == nil {
			continue
		}

		copied := *node
		if copied.Metadata == nil {
			copied.Metadata = &v1.Metadata{}
		} else {
			metadata := *copied.Metadata
			copied.Metadata = &metadata
		}
		if copied.Spec == nil {
			copied.Spec = &v1.StaticNodeSpec{}
		} else {
			spec := *copied.Spec
			copied.Spec = &spec
		}
		if copied.Metadata.Workspace == "" {
			copied.Metadata.Workspace = workspace
		}
		copied.Spec.Cluster = cluster

		items = append(items, copied)
	}

	return &v1.Cluster{
		Metadata: &v1.Metadata{Name: cluster, Workspace: workspace},
	}, &fakeStaticNodeLister{nodes: items}
}

func staticNodeClusterForTest() *v1.Cluster {
	cluster, _ := staticNodeClusterAndListerForTest(nil)
	return cluster
}

func staticNodeBaseResourceNodeForTest(
	id string,
	cpu float64,
	memory float64,
	availableCPU float64,
	availableMemory float64,
	product v1.AcceleratorProduct,
) ResourceNode {
	node := ResourceNode{
		ID: id,
		Status: &v1.NodeResourceStatus{
			ResourceStatus: v1.ResourceStatus{
				Allocatable: &v1.ResourceInfo{CPU: cpu, Memory: memory},
				Available:   &v1.ResourceInfo{CPU: availableCPU, Memory: availableMemory},
			},
		},
	}
	if product == "" {
		return node
	}

	node.Status.Allocatable.AcceleratorGroups = map[v1.AcceleratorType]*v1.AcceleratorGroup{
		v1.AcceleratorTypeNVIDIAGPU: {
			Quantity: 1,
			ProductGroups: map[v1.AcceleratorProduct]float64{
				product: 1,
			},
		},
	}
	node.Status.Available.AcceleratorGroups = map[v1.AcceleratorType]*v1.AcceleratorGroup{
		v1.AcceleratorTypeNVIDIAGPU: {
			Quantity: 1,
			ProductGroups: map[v1.AcceleratorProduct]float64{
				product: 1,
			},
		},
	}

	return node
}

func testEndpoint(name string, product string) *v1.Endpoint {
	return &v1.Endpoint{
		Metadata: &v1.Metadata{Name: name, Workspace: "default"},
		Spec: &v1.EndpointSpec{
			Resources: &v1.ResourceSpec{
				Accelerator: map[string]string{
					v1.AcceleratorProductKey: product,
				},
			},
		},
	}
}

func TestStaticNodeResourceClientBuildsResourceNodesFromDeviceSnapshots(t *testing.T) {
	client := newStaticNodeResourceClientForTest([]*v1.StaticNode{
		{
			Metadata: &v1.Metadata{Name: "head-0", Workspace: "default"},
			Spec: &v1.StaticNodeSpec{
				IP: "192.168.19.218",
			},
			Status: &v1.StaticNodeStatus{
				Accelerator: &v1.StaticNodeAcceleratorStatus{
					Type: v1.AcceleratorTypeNVIDIAGPU.String(),
					Devices: []v1.StaticNodeAcceleratorDeviceStatus{
						{UUID: "GPU-abc", ProductModel: "NVIDIA_Tesla_T4", MinorNumber: intPtr(3), MemoryMiB: 15360, Healthy: true},
						{UUID: "GPU-def", ProductModel: "NVIDIA_Tesla_T4", MinorNumber: intPtr(0), MemoryMiB: 15360, Healthy: false},
					},
				},
				Allocations: []v1.StaticNodeAllocationStatus{
					{
						Devices: []v1.DeviceAllocation{
							{UUID: "GPU-abc", MemoryMiB: 7680, CoreUnits: 50},
							{UUID: "GPU-def", MemoryMiB: 7680, CoreUnits: 50},
						},
					},
				},
			},
		},
	}, staticNodeBaseClient{nodes: []ResourceNode{
		staticNodeBaseResourceNodeForTest("192.168.19.218", 0, 0, 0, 0, "NVIDIA_Tesla_T4"),
	}})

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	assert.Equal(t, "192.168.19.218", nodes[0].ID)
	require.NotNil(t, nodes[0].Status)
	assert.Equal(t, float64(1), nodes[0].Status.Allocatable.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU].Quantity)
	allocatableProduct := nodes[0].Status.Allocatable.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU].
		Products["NVIDIA_Tesla_T4"]
	require.NotNil(t, allocatableProduct.Virtualization)
	assert.Equal(t, float64(1), allocatableProduct.Quantity)
	assert.Equal(t, float64(30720), allocatableProduct.Virtualization.MemoryMiB)
	assert.Equal(t, float64(200), allocatableProduct.Virtualization.CoreUnits)
	assert.Equal(t, float64(1), nodes[0].Status.Available.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU].Quantity)
	availableProduct := nodes[0].Status.Available.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU].
		Products["NVIDIA_Tesla_T4"]
	require.NotNil(t, availableProduct.Virtualization)
	assert.Equal(t, float64(1), availableProduct.Quantity)
	assert.Equal(t, float64(15360), availableProduct.Virtualization.MemoryMiB)
	assert.Equal(t, float64(100), availableProduct.Virtualization.CoreUnits)
	require.Len(t, nodes[0].Status.Devices, 2)
	assert.True(t, nodes[0].Status.Devices[0].Health)
	assert.Equal(t, int64(7680), nodes[0].Status.Devices[0].Available.MemoryMiB)
	assert.Equal(t, int64(50), nodes[0].Status.Devices[0].Available.CoreUnits)
	assert.False(t, nodes[0].Status.Devices[1].Health)
	assert.Equal(t, &v1.DeviceResourcePool{MemoryMiB: 15360, CoreUnits: 100}, nodes[0].Status.Devices[1].Allocatable)
	assert.Equal(t, nodes[0].Status.Devices[0].Available, nodes[0].Status.Devices[1].Available)
	require.NotNil(t, nodes[0].Status.Devices[0].Order)
	assert.Equal(t, 1, *nodes[0].Status.Devices[0].Order)
	require.NotNil(t, nodes[0].Status.Devices[1].Order)
	assert.Equal(t, 0, *nodes[0].Status.Devices[1].Order)
	require.NotNil(t, nodes[0].AcceleratorMetadata[v1.AcceleratorTypeNVIDIAGPU])
	assert.Equal(t, float64(15360),
		nodes[0].AcceleratorMetadata[v1.AcceleratorTypeNVIDIAGPU].Products["NVIDIA_Tesla_T4"].MemoryTotalMiB)
}

func TestStaticNodeResourceClientCompletesCPUAndMemoryFromBaseResources(t *testing.T) {
	client := newStaticNodeResourceClientForTest([]*v1.StaticNode{
		{
			Metadata: &v1.Metadata{Name: "head-0", Workspace: "default"},
			Spec: &v1.StaticNodeSpec{
				IP: "192.168.19.218",
			},
			Status: &v1.StaticNodeStatus{
				Accelerator: &v1.StaticNodeAcceleratorStatus{
					Type: v1.AcceleratorTypeNVIDIAGPU.String(),
					Devices: []v1.StaticNodeAcceleratorDeviceStatus{
						{UUID: "GPU-abc", ProductModel: "NVIDIA_Tesla_T4", MemoryMiB: 15360, Healthy: true},
					},
				},
			},
		},
	}, staticNodeBaseClient{nodes: []ResourceNode{
		staticNodeBaseResourceNodeForTest("192.168.19.218", 32, 64, 24, 48, "NVIDIA_Tesla_T4"),
	}})

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	require.NotNil(t, nodes[0].Status)
	require.NotNil(t, nodes[0].Status.Allocatable)
	require.NotNil(t, nodes[0].Status.Available)
	assert.Equal(t, float64(32), nodes[0].Status.Allocatable.CPU)
	assert.Equal(t, float64(64), nodes[0].Status.Allocatable.Memory)
	assert.Equal(t, float64(24), nodes[0].Status.Available.CPU)
	assert.Equal(t, float64(48), nodes[0].Status.Available.Memory)

	resources := buildClusterResourcesFromResourceNodes(nodes)
	assert.Equal(t, float64(32), resources.Allocatable.CPU)
	assert.Equal(t, float64(64), resources.Allocatable.Memory)
	assert.Equal(t, float64(24), resources.Available.CPU)
	assert.Equal(t, float64(48), resources.Available.Memory)
}

func TestStaticNodeResourceClientUsesBaseRayAcceleratorQuantities(t *testing.T) {
	client := newStaticNodeResourceClientForTest([]*v1.StaticNode{
		{
			Metadata: &v1.Metadata{Name: "head-0", Workspace: "default"},
			Spec: &v1.StaticNodeSpec{
				IP: "192.168.19.218",
			},
			Status: &v1.StaticNodeStatus{
				Accelerator: &v1.StaticNodeAcceleratorStatus{
					Type: v1.AcceleratorTypeNVIDIAGPU.String(),
					Devices: []v1.StaticNodeAcceleratorDeviceStatus{
						{UUID: "GPU-abc", ProductModel: "NVIDIA_Tesla_T4", MemoryMiB: 15360, Healthy: false},
						{UUID: "GPU-def", ProductModel: "NVIDIA_Tesla_T4", MemoryMiB: 15360, Healthy: false},
					},
				},
				Allocations: []v1.StaticNodeAllocationStatus{
					{
						Devices: []v1.DeviceAllocation{
							{UUID: "GPU-abc", MemoryMiB: 15360, CoreUnits: 100},
							{UUID: "GPU-def", MemoryMiB: 7680, CoreUnits: 50},
						},
					},
				},
			},
		},
	}, staticNodeBaseClient{nodes: []ResourceNode{
		{
			ID: "192.168.19.218",
			Status: &v1.NodeResourceStatus{
				ResourceStatus: v1.ResourceStatus{
					Allocatable: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 1.5,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA_Tesla_T4": 1.5,
								},
							},
						},
					},
					Available: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 0.5,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA_Tesla_T4": 0.5,
								},
							},
						},
					},
				},
			},
		},
	}})

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	allocatable := nodes[0].Status.Allocatable.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU]
	require.NotNil(t, allocatable)
	assert.Equal(t, float64(1.5), allocatable.Quantity)
	assert.Equal(t, float64(1.5), allocatable.ProductGroups["NVIDIA_Tesla_T4"])
	assert.Equal(t, float64(1.5), allocatable.Products["NVIDIA_Tesla_T4"].Quantity)
	require.NotNil(t, allocatable.Products["NVIDIA_Tesla_T4"].Virtualization)
	assert.Equal(t, float64(30720), allocatable.Products["NVIDIA_Tesla_T4"].Virtualization.MemoryMiB)
	assert.Equal(t, float64(200), allocatable.Products["NVIDIA_Tesla_T4"].Virtualization.CoreUnits)

	available := nodes[0].Status.Available.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU]
	require.NotNil(t, available)
	assert.Equal(t, float64(0.5), available.Quantity)
	assert.Equal(t, float64(0.5), available.ProductGroups["NVIDIA_Tesla_T4"])
	assert.Equal(t, float64(0.5), available.Products["NVIDIA_Tesla_T4"].Quantity)
	require.NotNil(t, available.Products["NVIDIA_Tesla_T4"].Virtualization)
	assert.Equal(t, float64(7680), available.Products["NVIDIA_Tesla_T4"].Virtualization.MemoryMiB)
	assert.Equal(t, float64(50), available.Products["NVIDIA_Tesla_T4"].Virtualization.CoreUnits)
}

func TestStaticNodeResourceClientUsesBaseRayAvailableQuantityWhenSnapshotHasNoAvailableDevices(t *testing.T) {
	client := newStaticNodeResourceClientForTest([]*v1.StaticNode{
		{
			Metadata: &v1.Metadata{Name: "head-0", Workspace: "default"},
			Spec: &v1.StaticNodeSpec{
				IP: "192.168.19.218",
			},
			Status: &v1.StaticNodeStatus{
				Accelerator: &v1.StaticNodeAcceleratorStatus{
					Type: v1.AcceleratorTypeNVIDIAGPU.String(),
					Devices: []v1.StaticNodeAcceleratorDeviceStatus{
						{UUID: "GPU-abc", ProductModel: "NVIDIA_Tesla_T4", MemoryMiB: 15360, Healthy: false},
						{UUID: "GPU-def", ProductModel: "NVIDIA_Tesla_T4", MemoryMiB: 15360, Healthy: false},
					},
				},
				Allocations: []v1.StaticNodeAllocationStatus{
					{
						Devices: []v1.DeviceAllocation{
							{UUID: "GPU-abc", MemoryMiB: 15360, CoreUnits: 100},
							{UUID: "GPU-def", MemoryMiB: 15360, CoreUnits: 100},
						},
					},
				},
			},
		},
	}, staticNodeBaseClient{nodes: []ResourceNode{
		{
			ID: "192.168.19.218",
			Status: &v1.NodeResourceStatus{
				ResourceStatus: v1.ResourceStatus{
					Allocatable: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 2,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA_Tesla_T4": 2,
								},
							},
						},
					},
					Available: &v1.ResourceInfo{
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 0.5,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA_Tesla_T4": 0.5,
								},
							},
						},
					},
				},
			},
		},
	}})

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	available := nodes[0].Status.Available.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU]
	require.NotNil(t, available)
	assert.Equal(t, float64(0.5), available.Quantity)
	assert.Equal(t, float64(0.5), available.ProductGroups["NVIDIA_Tesla_T4"])
	assert.Equal(t, float64(0.5), available.Products["NVIDIA_Tesla_T4"].Quantity)
	assert.Nil(t, available.Products["NVIDIA_Tesla_T4"].Virtualization)
}

func TestStaticNodeResourceClientUsesRayProductKeyFromBaseResources(t *testing.T) {
	node := &v1.StaticNode{
		Metadata: &v1.Metadata{Name: "head-0", Workspace: "default"},
		Spec: &v1.StaticNodeSpec{
			IP: "192.168.19.218",
		},
		Status: &v1.StaticNodeStatus{
			Accelerator: &v1.StaticNodeAcceleratorStatus{
				Type: v1.AcceleratorTypeNVIDIAGPU.String(),
				Devices: []v1.StaticNodeAcceleratorDeviceStatus{
					{
						UUID:         "GPU-abc",
						ProductName:  "NVIDIA L20",
						ProductModel: "NVIDIA L20",
						MemoryMiB:    49152,
						Healthy:      true,
					},
				},
			},
		},
	}
	client := newStaticNodeResourceClientForTest([]*v1.StaticNode{
		node,
	}, staticNodeBaseClient{nodes: []ResourceNode{
		{
			ID: "192.168.19.218",
			Status: &v1.NodeResourceStatus{
				ResourceStatus: v1.ResourceStatus{
					Allocatable: &v1.ResourceInfo{
						CPU:    32,
						Memory: 64,
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 1,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA-L20": 1,
								},
							},
						},
					},
					Available: &v1.ResourceInfo{
						CPU:    32,
						Memory: 64,
						AcceleratorGroups: map[v1.AcceleratorType]*v1.AcceleratorGroup{
							v1.AcceleratorTypeNVIDIAGPU: {
								Quantity: 1,
								ProductGroups: map[v1.AcceleratorProduct]float64{
									"NVIDIA-L20": 1,
								},
							},
						},
					},
				},
			},
		},
	}})

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.NoError(t, err)
	require.Len(t, nodes, 1)
	require.Len(t, nodes[0].Status.Devices, 1)
	assert.Equal(t, "NVIDIA-L20", nodes[0].Status.Devices[0].Product)
	assert.Equal(t, "NVIDIA L20", node.Status.Accelerator.Devices[0].ProductModel)
	assert.Contains(t,
		nodes[0].Status.Allocatable.AcceleratorGroups[v1.AcceleratorTypeNVIDIAGPU].ProductGroups,
		v1.AcceleratorProduct("NVIDIA-L20"))
	require.NotNil(t, nodes[0].AcceleratorMetadata[v1.AcceleratorTypeNVIDIAGPU])
	assert.Contains(t,
		nodes[0].AcceleratorMetadata[v1.AcceleratorTypeNVIDIAGPU].Products,
		v1.AcceleratorProduct("NVIDIA-L20"))
}

func TestStaticNodeResourceClientCollectsVLLMStartupMemory(t *testing.T) {
	const running = dashboard.ApplicationStatusRunning
	cached := v1.ReplicaDeviceAllocation{
		ReplicaID: "replica-a", ContainerID: "actor-1", ModelWeightsMiB: ptr.To(10752.0), KVCacheCapacityMiB: ptr.To(4352.0),
	}
	empty := v1.ReplicaDeviceAllocation{ReplicaID: "replica-a", ContainerID: "actor-1"}
	for _, tc := range []struct {
		name, state, engine, override string
		previous                      *v1.ReplicaDeviceAllocation
		read, expired                 bool
		wantID                        string
		weights, cache                *float64
	}{
		{name: "starting skips incomplete logs", state: "STARTING"},
		{name: "stopping retains cached values", state: "STOPPING", previous: &cached,
			wantID: "actor-1", weights: cached.ModelWeightsMiB, cache: cached.KVCacheCapacityMiB},
		{name: "running collects both streams", state: running, read: true,
			wantID: "actor-1", weights: cached.ModelWeightsMiB, cache: cached.KVCacheCapacityMiB},
		{name: "cached completion without matching lines", state: running, previous: &empty, wantID: "actor-1"},
		{name: "cached block override", state: running, previous: &cached, override: "num_gpu_blocks_override",
			wantID: "actor-1", weights: cached.ModelWeightsMiB},
		{name: "fresh block override", state: running, read: true, override: "num-gpu-blocks-override",
			wantID: "actor-1", weights: cached.ModelWeightsMiB},
		{name: "expired context skips reads", state: running, expired: true},
		{name: "other engines skip startup logs", state: running, engine: v1.EngineNameSGLang},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dash := dashboardmocks.NewMockDashboardService(t)
			if tc.read {
				dash.On("GetActorLogHead", mock.Anything, "actor-1", "out", startupLogLimitBytes).Return("Model loading took 10.5 GiB\n", nil).Once()
				dash.On("GetActorLogHead", mock.Anything, "actor-1", "err", startupLogLimitBytes).Return("Available KV cache memory: 4.25 GiB\n", nil).Once()
			}
			client := NewStaticNodeClusterResourceClientWithDashboard(nil, nil, dash, map[string]string{"actor-1": tc.state})
			endpoint := testEndpoint("chat", "NVIDIA-L20")
			endpoint.Spec.Engine = &v1.EndpointEngineSpec{Engine: v1.EngineNameVLLM}
			if tc.engine != "" {
				endpoint.Spec.Engine.Engine = tc.engine
			}
			if tc.override != "" {
				endpoint.Spec.Variables = map[string]any{"engine_args": map[string]any{tc.override: 128}}
			}
			if tc.previous != nil {
				endpoint.Status = &v1.EndpointStatus{Resources: &v1.EndpointResourceStatus{Replicas: []v1.ReplicaDeviceAllocation{*tc.previous}}}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.expired {
				cancel()
			}
			instance := &EndpointInstanceResource{ReplicaID: "replica-a"}
			client.populateEndpointStartupMemoryStats(ctx, endpoint, map[string]*EndpointInstanceResource{"actor-1": instance})
			require.Equal(t, tc.wantID, instance.ContainerID)
			require.Equal(t, tc.weights, instance.ModelWeightsMiB)
			require.Equal(t, tc.cache, instance.KVCacheCapacityMiB)
		})
	}
}

func TestStaticNodeResourceClientRetriesStartupLogsAfterActorReplacement(t *testing.T) {
	dash := dashboardmocks.NewMockDashboardService(t)
	client := NewStaticNodeClusterResourceClientWithDashboard(nil, nil, dash, map[string]string{
		"actor-1": dashboard.ApplicationStatusRunning, "actor-2": dashboard.ApplicationStatusRunning,
	})
	endpoint := testEndpoint("chat", "NVIDIA-L20")
	endpoint.Spec.Engine = &v1.EndpointEngineSpec{Engine: v1.EngineNameVLLM}
	collect := func(id, replicaID string) *EndpointInstanceResource {
		instance := &EndpointInstanceResource{ReplicaID: replicaID}
		client.populateEndpointStartupMemoryStats(context.Background(), endpoint, map[string]*EndpointInstanceResource{id: instance})
		endpoint.Status = &v1.EndpointStatus{Resources: &v1.EndpointResourceStatus{Replicas: []v1.ReplicaDeviceAllocation{{
			ReplicaID: instance.ReplicaID, ContainerID: instance.ContainerID,
			ModelWeightsMiB: instance.ModelWeightsMiB, KVCacheCapacityMiB: instance.KVCacheCapacityMiB,
		}}}}
		return instance
	}

	dash.On("GetActorLogHead", mock.Anything, "actor-1", "out", startupLogLimitBytes).Return("starting up\n", nil).Once()
	dash.On("GetActorLogHead", mock.Anything, "actor-1", "err", startupLogLimitBytes).Return("", nil).Once()
	require.Equal(t, &EndpointInstanceResource{ReplicaID: "replica-a", ContainerID: "actor-1"}, collect("actor-1", "replica-a"))

	dash.On("GetActorLogHead", mock.Anything, "actor-2", "out", startupLogLimitBytes).Run(func(args mock.Arguments) {
		ctx := args.Get(0).(context.Context)
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), startupLogTimeout)
	}).Return("", errors.New("dashboard unavailable")).Once()
	require.Equal(t, &EndpointInstanceResource{ReplicaID: "replica-b"}, collect("actor-2", "replica-b"))

	dash.On("GetActorLogHead", mock.Anything, "actor-2", "out", startupLogLimitBytes).Return("Model loading took 6 GiB\n", nil).Twice()
	dash.On("GetActorLogHead", mock.Anything, "actor-2", "err", startupLogLimitBytes).Return("", errors.New("stderr unavailable")).Once()
	require.Equal(t, &EndpointInstanceResource{ReplicaID: "replica-b"}, collect("actor-2", "replica-b"))

	dash.On("GetActorLogHead", mock.Anything, "actor-2", "err", startupLogLimitBytes).Return("Available KV cache memory: 8 GiB\n", nil).Once()
	require.Equal(t, &EndpointInstanceResource{
		ReplicaID: "replica-b", ContainerID: "actor-2", ModelWeightsMiB: ptr.To(6144.0), KVCacheCapacityMiB: ptr.To(8192.0),
	}, collect("actor-2", "replica-b"))
}

func TestStaticNodeResourceClientUsesBaseResourcesForCPUOnlySnapshots(t *testing.T) {
	client := newStaticNodeResourceClientForTest([]*v1.StaticNode{
		{
			Metadata: &v1.Metadata{Name: "head-0"},
			Spec:     &v1.StaticNodeSpec{IP: "192.168.19.218"},
			Status: &v1.StaticNodeStatus{
				Accelerator: &v1.StaticNodeAcceleratorStatus{Type: v1.StaticNodeAcceleratorTypeCPU},
			},
		},
		{
			Metadata: &v1.Metadata{Name: "worker-0"},
			Spec:     &v1.StaticNodeSpec{IP: "192.168.19.219"},
			Status: &v1.StaticNodeStatus{
				Accelerator: &v1.StaticNodeAcceleratorStatus{
					Type: v1.AcceleratorTypeNVIDIAGPU.String(),
					Devices: []v1.StaticNodeAcceleratorDeviceStatus{
						{UUID: "GPU-abc", ProductModel: "NVIDIA_Tesla_T4", MemoryMiB: 15360, Healthy: true},
					},
				},
			},
		},
	}, staticNodeBaseClient{nodes: []ResourceNode{
		staticNodeBaseResourceNodeForTest("192.168.19.218", 8, 16, 6, 12, ""),
		staticNodeBaseResourceNodeForTest("192.168.19.219", 32, 64, 24, 48, "NVIDIA_Tesla_T4"),
	}})

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.NoError(t, err)
	require.Len(t, nodes, 2)
	assert.Equal(t, "192.168.19.218", nodes[0].ID)
	assert.Empty(t, nodes[0].Status.Devices)
	assert.Equal(t, float64(8), nodes[0].Status.Allocatable.CPU)
	assert.Equal(t, float64(6), nodes[0].Status.Available.CPU)
	assert.Equal(t, "192.168.19.219", nodes[1].ID)
	require.Len(t, nodes[1].Status.Devices, 1)
}

func TestStaticNodeResourceClientRequiresFullDeviceSnapshotCoverage(t *testing.T) {
	client := newStaticNodeResourceClientForTest([]*v1.StaticNode{
		{
			Metadata: &v1.Metadata{Name: "head-0"},
			Spec:     &v1.StaticNodeSpec{IP: "192.168.19.218"},
			Status: &v1.StaticNodeStatus{
				Accelerator: &v1.StaticNodeAcceleratorStatus{
					Type: v1.AcceleratorTypeNVIDIAGPU.String(),
					Devices: []v1.StaticNodeAcceleratorDeviceStatus{
						{UUID: "GPU-abc", ProductModel: "NVIDIA_Tesla_T4", MemoryMiB: 15360, Healthy: true},
					},
				},
			},
		},
		{
			Metadata: &v1.Metadata{Name: "worker-0"},
			Spec:     &v1.StaticNodeSpec{IP: "192.168.19.219"},
			Status:   &v1.StaticNodeStatus{},
		},
	}, nil)

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.ErrorIs(t, err, ErrIncompleteStaticNodeDeviceSnapshots)
	assert.Nil(t, nodes)
}

func TestStaticNodeResourceClientReturnsBaseResourcesWhenStaticNodesDoNotExist(t *testing.T) {
	client := newStaticNodeResourceClientForTest(nil, staticNodeBaseClient{nodes: []ResourceNode{
		staticNodeBaseResourceNodeForTest("192.168.19.218", 32, 64, 24, 48, "NVIDIA_Tesla_T4"),
		staticNodeBaseResourceNodeForTest("192.168.19.219", 16, 32, 12, 24, "NVIDIA_Tesla_T4"),
	}})

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.NoError(t, err)
	require.Len(t, nodes, 2)
	assert.Equal(t, "192.168.19.218", nodes[0].ID)
	assert.Empty(t, nodes[0].Status.Devices)
	assert.Equal(t, float64(32), nodes[0].Status.Allocatable.CPU)
	assert.Equal(t, "192.168.19.219", nodes[1].ID)
	assert.Empty(t, nodes[1].Status.Devices)
	assert.Equal(t, float64(16), nodes[1].Status.Allocatable.CPU)
}

func TestStaticNodeResourceClientDoesNotFallbackForIncompleteDeviceSnapshots(t *testing.T) {
	client := newStaticNodeResourceClientForTest([]*v1.StaticNode{
		{
			Metadata: &v1.Metadata{Name: "head-0"},
			Spec:     &v1.StaticNodeSpec{IP: "192.168.19.218"},
			Status: &v1.StaticNodeStatus{
				Accelerator: &v1.StaticNodeAcceleratorStatus{
					Type: v1.AcceleratorTypeNVIDIAGPU.String(),
					Devices: []v1.StaticNodeAcceleratorDeviceStatus{
						{UUID: "GPU-abc", ProductModel: "NVIDIA_Tesla_T4", MemoryMiB: 15360, Healthy: true},
					},
				},
			},
		},
		{
			Metadata: &v1.Metadata{Name: "worker-0"},
			Spec:     &v1.StaticNodeSpec{IP: "192.168.19.219"},
			Status:   &v1.StaticNodeStatus{},
		},
	}, staticNodeBaseClient{nodes: []ResourceNode{
		staticNodeBaseResourceNodeForTest("192.168.19.218", 32, 64, 24, 48, "NVIDIA_Tesla_T4"),
		staticNodeBaseResourceNodeForTest("192.168.19.219", 16, 32, 12, 24, "NVIDIA_Tesla_T4"),
	}})

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.ErrorIs(t, err, ErrIncompleteStaticNodeDeviceSnapshots)
	assert.Nil(t, nodes)
}

func TestStaticNodeResourceClientReturnsBaseResourceClientError(t *testing.T) {
	expectedErr := errors.New("ray nodes")
	client := newStaticNodeResourceClientForTest([]*v1.StaticNode{
		{
			Metadata: &v1.Metadata{Name: "head-0"},
			Spec:     &v1.StaticNodeSpec{IP: "192.168.19.218"},
			Status: &v1.StaticNodeStatus{
				Accelerator: &v1.StaticNodeAcceleratorStatus{
					Type: v1.AcceleratorTypeNVIDIAGPU.String(),
					Devices: []v1.StaticNodeAcceleratorDeviceStatus{
						{UUID: "GPU-abc", ProductModel: "NVIDIA_Tesla_T4", MemoryMiB: 15360, Healthy: true},
					},
				},
			},
		},
	}, staticNodeBaseClient{err: expectedErr})

	nodes, err := client.ListNodes(context.Background(), staticNodeClusterForTest())

	require.ErrorIs(t, err, expectedErr)
	assert.Nil(t, nodes)
}

func intPtr(value int) *int {
	return &value
}
