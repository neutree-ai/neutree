package resource

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
	dashboardmocks "github.com/neutree-ai/neutree/internal/ray/dashboard/mocks"
	storagemocks "github.com/neutree-ai/neutree/pkg/storage/mocks"
)

func TestStaticNodeResourceClientActorFirstAllocations(t *testing.T) {
	actorA := dashboard.Actor{
		ActorID: "actor-a", State: "ALIVE", NodeID: "node-a", Name: "SERVE_REPLICA::default_model#Backend#replica-a",
		ClassName: "ServeReplica:default_model:Backend", RequiredResources: map[string]float64{"CPU": 1.5, "memory": 2 * 1024 * 1024 * 1024, "GPU": 1},
	}
	actorB := dashboard.Actor{
		ActorID: "actor-b", State: "ALIVE", NodeID: "node-b", Name: "SERVE_REPLICA::default_model#Backend#replica-b",
		ClassName: "ServeReplica:default_model:Backend", RequiredResources: actorA.RequiredResources,
	}
	controller := dashboard.Actor{ActorID: "controller", State: "ALIVE", ClassName: "ServeReplica:default_model:Controller", NodeID: "node-a"}
	nodes := []v1.StaticNode{{
		Metadata: &v1.Metadata{Workspace: "default"},
		Spec:     &v1.StaticNodeSpec{Cluster: "static-cluster", IP: "10.0.0.1"},
		Status: &v1.StaticNodeStatus{Allocations: []v1.StaticNodeAllocationStatus{
			{Workspace: "default", Endpoint: "model", ReplicaID: "replica-a", RuntimeID: "actor-a",
				Devices: []v1.DeviceAllocation{{UUID: "GPU-a", Product: "raw-product", MemoryMiB: 49152, CoreUnits: 100}}},
			{Workspace: "default", Endpoint: "model", ReplicaID: "old-replica", RuntimeID: "old-actor", Devices: []v1.DeviceAllocation{{UUID: "GPU-old"}}},
		}},
	}}
	first := EndpointInstanceResource{
		InstanceID: "replica-a", ReplicaID: "replica-a", NodeID: "10.0.0.1",
		CPUCores: ptr.To(1.5), MemoryGiB: ptr.To(2.0),
		Devices: []v1.DeviceAllocation{{NodeID: "10.0.0.1", UUID: "GPU-a", Product: "NVIDIA-L20", MemoryMiB: 49152, CoreUnits: 100}},
	}
	second := EndpointInstanceResource{
		InstanceID: "replica-b", ReplicaID: "replica-b", NodeID: "10.0.0.2", CPUCores: ptr.To(1.5), MemoryGiB: ptr.To(2.0),
	}
	cpuActor := dashboard.Actor{
		ActorID: "cpu", State: "ALIVE", NodeID: "node-b", Name: "SERVE_REPLICA::default_model#Backend#replica-cpu",
		ClassName: "ServeReplica:default_model:Backend", RequiredResources: map[string]float64{"CPU": 1},
	}
	unknown, dead := actorA, actorA
	unknown.RequiredResources, dead.State = nil, "DEAD"
	unknownHost := first
	unknownHost.CPUCores, unknownHost.MemoryGiB = nil, nil
	queryErr := errors.New("actor query unavailable")
	serveStates := map[string]string{
		"actor-a": "STOPPING", "actor-b": "STARTING",
		"cpu": dashboard.ApplicationStatusRunning, "controller": dashboard.ApplicationStatusRunning,
	}

	for _, tc := range []struct {
		name      string
		product   string
		actors    []dashboard.Actor
		nodes     []v1.StaticNode
		failActor string
		want      []EndpointInstanceResource
	}{
		{name: "live replicas retain allocations during Serve transitions", actors: []dashboard.Actor{actorA, actorB, controller}, nodes: nodes, product: "NVIDIA-L20",
			want: []EndpointInstanceResource{first, second}},
		{name: "running CPU replica without device allocations", actors: []dashboard.Actor{cpuActor}, want: []EndpointInstanceResource{{
			InstanceID: "replica-cpu", ReplicaID: "replica-cpu", NodeID: "10.0.0.2", CPUCores: ptr.To(1.0), MemoryGiB: ptr.To(0.0),
		}}},
		{name: "unknown reservations retain devices", actors: []dashboard.Actor{unknown}, nodes: nodes, product: "NVIDIA-L20", want: []EndpointInstanceResource{unknownHost}},
		{name: "dead actor loses its static allocation", actors: []dashboard.Actor{dead, actorB}, nodes: nodes, product: "NVIDIA-L20", want: []EndpointInstanceResource{second}},
		{name: "partial actor query failure", actors: []dashboard.Actor{actorA, actorB}, failActor: "actor-b"},
		{name: "empty application"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dash := dashboardmocks.NewMockDashboardService(t)
			store := storagemocks.NewMockStorage(t)
			states := map[string]string{}
			if len(tc.actors) > 0 {
				dash.On("ListNodes").Return([]v1.NodeSummary{
					{IP: "10.0.0.1", Raylet: v1.Raylet{NodeID: "node-a", State: v1.AliveNodeState}},
					{IP: "10.0.0.2", Raylet: v1.Raylet{NodeID: "node-b", State: v1.AliveNodeState}},
				}, nil).Once()
			}
			for _, actor := range tc.actors {
				states[actor.ActorID] = serveStates[actor.ActorID]
				filters := []dashboard.ActorFilter{{Key: "actor_id", Predicate: "=", Value: actor.ActorID}}
				call := dash.On("ListActors", filters, true, 1).Once()
				if actor.ActorID == tc.failActor {
					call.Return(nil, queryErr)
					continue
				}
				call.Return(&dashboard.ActorsResponse{Result: true, Data: dashboard.ActorsResponseData{Result: dashboard.ActorsListResult{
					Total: 1, NumAfterTruncation: 1, NumFiltered: 1, Result: []dashboard.Actor{actor},
				}}}, nil)
			}
			if len(tc.want) > 0 {
				store.On("ListStaticNode", mock.Anything).Return(tc.nodes, nil).Once()
			}
			client := NewStaticNodeClusterResourceClientWithDashboard(store, nil, dash, states)
			instances, err := client.ListEndpointInstances(context.Background(), staticNodeClusterForTest(), testEndpoint("model", tc.product))
			if tc.failActor != "" {
				require.ErrorIs(t, err, queryErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, instances)
		})
	}
}
