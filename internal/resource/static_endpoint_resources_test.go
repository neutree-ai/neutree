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
		ActorID: "actor-a", State: "ALIVE", NodeID: "node-a", Name: "SERVE_REPLICA::default_model#Encoder#replica-a",
		ClassName: "ServeReplica:default_model:Encoder", RequiredResources: map[string]float64{"CPU": 0.25, "memory": 1024 * 1024, "GPU": 1},
	}
	actorB := dashboard.Actor{
		ActorID: "actor-b", State: "ALIVE", NodeID: "node-b", Name: "SERVE_REPLICA::default_model#Backend#replica-b",
		ClassName: "ServeReplica:default_model:Backend", RequiredResources: map[string]float64{},
	}
	controller := dashboard.Actor{ActorID: "controller", State: "ALIVE", ClassName: "ServeReplica:default_model:Controller", NodeID: "node-a"}
	nodes := []v1.StaticNode{{
		Metadata: &v1.Metadata{Workspace: "default"},
		Spec:     &v1.StaticNodeSpec{Cluster: "static-cluster", IP: "10.0.0.1"},
		Status: &v1.StaticNodeStatus{Allocations: []v1.StaticNodeAllocationStatus{
			{Workspace: "default", Endpoint: "model", ReplicaID: "actor-a", RuntimeID: "actor-a",
				Devices: []v1.DeviceAllocation{{UUID: "GPU-a", Product: "raw-product", MemoryMiB: 49152, CoreUnits: 100}}},
			{Workspace: "default", Endpoint: "model", ReplicaID: "old-replica", RuntimeID: "old-actor", Devices: []v1.DeviceAllocation{{UUID: "GPU-old"}}},
			{Workspace: "default", Endpoint: "other", RuntimeID: "other-actor", Devices: []v1.DeviceAllocation{{UUID: "GPU-other"}}},
		}},
	}}
	first := EndpointInstanceResource{
		InstanceID: "replica-a", ReplicaID: "replica-a", NodeID: "10.0.0.1",
		CPUCores: ptr.To(0.25), MemoryGiB: ptr.To(1.0 / 1024),
		Devices: []v1.DeviceAllocation{{NodeID: "10.0.0.1", UUID: "GPU-a", Product: "NVIDIA-L20", MemoryMiB: 49152, CoreUnits: 100}},
	}
	second := EndpointInstanceResource{
		InstanceID: "replica-b", ReplicaID: "replica-b", NodeID: "10.0.0.2", CPUCores: ptr.To(0.0), MemoryGiB: ptr.To(0.0),
	}
	unknown, moved, restarting := actorA, actorA, actorA
	unknown.RequiredResources, moved.NodeID, restarting.State = nil, "node-b", "RESTARTING"
	unknownHost, movedHost := first, first
	unknownHost.CPUCores, unknownHost.MemoryGiB = nil, nil
	movedHost.NodeID, movedHost.Devices = "10.0.0.2", nil
	queryErr := errors.New("actor query unavailable")
	serveStates := map[string]string{"actor-a": "STARTING", "actor-b": "STOPPING", "controller": dashboard.ApplicationStatusRunning}

	for _, tc := range []struct {
		name      string
		actors    []dashboard.Actor
		nodes     []v1.StaticNode
		failActor string
		want      []EndpointInstanceResource
	}{
		{name: "live replicas retain allocations during Serve transitions", actors: []dashboard.Actor{actorA, actorB, controller}, nodes: nodes,
			want: []EndpointInstanceResource{first, second}},
		{name: "only current actors receive matching devices and endpoint product", actors: []dashboard.Actor{actorA}, nodes: nodes, want: []EndpointInstanceResource{first}},
		{name: "no static nodes", actors: []dashboard.Actor{actorB}, want: []EndpointInstanceResource{second}},
		{name: "unknown reservations retain devices", actors: []dashboard.Actor{unknown}, nodes: nodes, want: []EndpointInstanceResource{unknownHost}},
		{name: "restarting actor loses its static allocation", actors: []dashboard.Actor{restarting, actorB}, nodes: nodes, want: []EndpointInstanceResource{second}},
		{name: "actor moved off the device node", actors: []dashboard.Actor{moved}, nodes: nodes, want: []EndpointInstanceResource{movedHost}},
		{name: "actor query failure", actors: []dashboard.Actor{actorA}, failActor: "actor-a"},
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
			instances, err := client.ListEndpointInstances(context.Background(), staticNodeClusterForTest(), testEndpoint("model", "NVIDIA-L20"))
			if tc.failActor != "" {
				require.ErrorIs(t, err, queryErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, instances)
		})
	}
}
