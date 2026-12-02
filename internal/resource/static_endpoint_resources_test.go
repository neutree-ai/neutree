package resource

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
)

type hostAllocationDashboard struct {
	dashboard.DashboardService
	actors   map[string]dashboard.Actor
	nodes    []v1.NodeSummary
	err      error
	errActor string
}

func (d *hostAllocationDashboard) ListActors(filters []dashboard.ActorFilter, detail bool, _ int) (*dashboard.ActorsResponse, error) {
	var id string
	for _, filter := range filters {
		if filter.Key == "actor_id" && filter.Predicate == "=" {
			id = filter.Value
		}
	}
	if d.err != nil && (d.errActor == "" || d.errActor == id) {
		return nil, d.err
	}
	actors := []dashboard.Actor{}
	if actor, ok := d.actors[id]; ok {
		if !detail {
			actor.RequiredResources = nil
		}
		actors = append(actors, actor)
	}
	return &dashboard.ActorsResponse{Result: true, Data: dashboard.ActorsResponseData{Result: dashboard.ActorsListResult{
		Total: len(d.actors), NumAfterTruncation: len(d.actors), NumFiltered: len(actors), Result: actors,
	}}}, nil
}

func (d *hostAllocationDashboard) ListNodes() ([]v1.NodeSummary, error) { return d.nodes, nil }

func TestStaticNodeResourceClientHostAllocations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*hostAllocationDashboard)
		want    int
		unknown bool
	}{
		{name: "reservations across nodes and explicit zero", want: 2},
		{name: "unknown resource detail", change: func(d *hostAllocationDashboard) {
			actor := d.actors["actor-a"]
			actor.RequiredResources = nil
			d.actors["actor-a"] = actor
		}, want: 2, unknown: true},
		{name: "restarting actor has stale node", change: func(d *hostAllocationDashboard) {
			actor := d.actors["actor-a"]
			actor.State = "RESTARTING"
			d.actors["actor-a"] = actor
		}, want: 2, unknown: true},
		{name: "actor no longer exists", change: func(d *hostAllocationDashboard) { delete(d.actors, "actor-a") }, want: 2, unknown: true},
		{name: "one host query fails without losing other instances", change: func(d *hostAllocationDashboard) {
			d.err = errors.New("actor details offline")
			d.errActor = "actor-a"
		}, want: 2, unknown: true},
		{name: "host query failure preserves device allocation", change: func(d *hostAllocationDashboard) { d.err = errors.New("dashboard offline") }, want: 1, unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &hostAllocationDashboard{
				actors: map[string]dashboard.Actor{
					"actor-a":    {ActorID: "actor-a", State: "ALIVE", PID: 10, NodeID: "node-a", RequiredResources: map[string]float64{"CPU": 0.25, "memory": 1024 * 1024, "GPU": 1}},
					"actor-b":    {ActorID: "actor-b", State: "ALIVE", PID: 11, NodeID: "node-b", RequiredResources: map[string]float64{}},
					"controller": {ActorID: "controller", State: "ALIVE", PID: 12, NodeID: "node-a", RequiredResources: map[string]float64{"CPU": 0.1}},
				},
				nodes: []v1.NodeSummary{
					{IP: "10.0.0.1", Raylet: v1.Raylet{NodeID: "node-a", State: v1.AliveNodeState}},
					{IP: "10.0.0.2", Raylet: v1.Raylet{NodeID: "node-b", State: v1.AliveNodeState}},
				},
			}
			if tc.change != nil {
				tc.change(d)
			}
			app := &dashboard.RayServeApplicationStatus{Deployments: map[string]dashboard.Deployment{
				"Encoder":    {Replicas: []dashboard.Replica{{ActorID: "actor-a", ReplicaID: "replica-a"}}},
				"Backend":    {Replicas: []dashboard.Replica{{ActorID: "actor-b", ReplicaID: "replica-b"}}},
				"Controller": {Replicas: []dashboard.Replica{{ActorID: "controller"}}},
			}}
			cluster, lister := staticNodeClusterAndListerForTest([]*v1.StaticNode{{
				Spec: &v1.StaticNodeSpec{IP: "10.0.0.1"},
				Status: &v1.StaticNodeStatus{Allocations: []v1.StaticNodeAllocationStatus{{
					Workspace: "default", Endpoint: "model", ReplicaID: "replica-a", RuntimeID: "actor-a",
					Devices: []v1.DeviceAllocation{{UUID: "GPU-a", Product: "NVIDIA-L20", MemoryMiB: 49152, CoreUnits: 100}},
				}}},
			}})
			client := NewStaticNodeClusterResourceClientWithDashboard(lister, nil, d, nil, app)
			endpoint := testEndpoint("model", "NVIDIA-L20")
			gpu := "1"
			endpoint.Spec.Resources.GPU = &gpu
			instances, err := client.ListEndpointInstances(context.Background(), cluster, endpoint)
			require.NoError(t, err)
			require.Len(t, instances, tc.want)
			require.Equal(t, "replica-a", instances[0].ReplicaID)
			require.Equal(t, "10.0.0.1", instances[0].NodeID)
			require.Equal(t, "GPU-a", instances[0].Devices[0].UUID)
			if tc.unknown {
				require.Nil(t, instances[0].CPUCores)
				require.Nil(t, instances[0].MemoryGiB)
			} else {
				require.Equal(t, 0.25, *instances[0].CPUCores)
				require.Equal(t, 1.0/1024, *instances[0].MemoryGiB)
			}
			if tc.want > 1 {
				last := instances[len(instances)-1]
				require.Equal(t, "replica-b", last.ReplicaID)
				require.Equal(t, 0.0, *last.CPUCores)
				require.Equal(t, 0.0, *last.MemoryGiB)
				require.Empty(t, last.Devices)
			}

		})
	}
}
