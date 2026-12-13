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

func TestStaticNodeResourceClientActorFirstAllocations(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*hostAllocationDashboard, map[string]string)
		want    []string
		unknown bool
		moved   bool
		wantErr bool
	}{
		{name: "actor identity wins and stale static instances are excluded", want: []string{"replica-a", "replica-b"}},
		{name: "only actors from the current application are selected", change: func(_ *hostAllocationDashboard, states map[string]string) { delete(states, "actor-b") }, want: []string{"replica-a"}},
		{name: "unknown resources remain omitted", change: func(d *hostAllocationDashboard, _ map[string]string) {
			actor := d.actors["actor-a"]
			actor.RequiredResources = nil
			d.actors["actor-a"] = actor
		}, want: []string{"replica-a", "replica-b"}, unknown: true},
		{name: "restarting actor cannot be restored from StaticNode", change: func(d *hostAllocationDashboard, _ map[string]string) {
			actor := d.actors["actor-a"]
			actor.State = "RESTARTING"
			d.actors["actor-a"] = actor
		}, want: []string{"replica-b"}},
		{name: "actor node wins over stale static configuration", change: func(d *hostAllocationDashboard, _ map[string]string) {
			actor := d.actors["actor-a"]
			actor.NodeID = "node-b"
			d.actors["actor-a"] = actor
		}, want: []string{"replica-a", "replica-b"}, moved: true},
		{name: "Actor query failure is not a static fallback", change: func(d *hostAllocationDashboard, _ map[string]string) { d.err = errors.New("Actor API unavailable") }, wantErr: true},
		{name: "partial Actor query failure is not a successful snapshot", change: func(d *hostAllocationDashboard, _ map[string]string) {
			d.err = errors.New("Actor query unavailable")
			d.errActor = "actor-b"
		}, wantErr: true},
		{name: "empty application actor set cannot restore static instances", change: func(_ *hostAllocationDashboard, states map[string]string) { clear(states) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &hostAllocationDashboard{
				actors: map[string]dashboard.Actor{
					"actor-a":    {ActorID: "actor-a", State: "ALIVE", Name: "SERVE_REPLICA::default_model#Encoder#replica-a", ClassName: "ServeReplica:default_model:Encoder", NodeID: "node-a", RequiredResources: map[string]float64{"CPU": 0.25, "memory": 1024 * 1024, "GPU": 1}},
					"actor-b":    {ActorID: "actor-b", State: "ALIVE", Name: "SERVE_REPLICA::default_model#Backend#replica-b", ClassName: "ServeReplica:default_model:Backend", NodeID: "node-b", RequiredResources: map[string]float64{}},
					"controller": {ActorID: "controller", State: "ALIVE", ClassName: "ServeReplica:default_model:Controller", NodeID: "node-a"},
				},
				nodes: []v1.NodeSummary{
					{IP: "10.0.0.1", Raylet: v1.Raylet{NodeID: "node-a", State: v1.AliveNodeState}},
					{IP: "10.0.0.2", Raylet: v1.Raylet{NodeID: "node-b", State: v1.AliveNodeState}},
				},
			}
			states := map[string]string{"actor-a": "STARTING", "actor-b": "STOPPING", "controller": dashboard.ApplicationStatusRunning}
			if tc.change != nil {
				tc.change(d, states)
			}
			cluster, lister := staticNodeClusterAndListerForTest([]*v1.StaticNode{{
				Spec: &v1.StaticNodeSpec{IP: "10.0.0.1"},
				Status: &v1.StaticNodeStatus{Allocations: []v1.StaticNodeAllocationStatus{
					{Workspace: "default", Endpoint: "model", ReplicaID: "actor-a", RuntimeID: "actor-a", Devices: []v1.DeviceAllocation{{UUID: "GPU-a", Product: "NVIDIA-L20", MemoryMiB: 49152, CoreUnits: 100}}},
					{Workspace: "default", Endpoint: "model", ReplicaID: "old-replica", RuntimeID: "old-actor", Devices: []v1.DeviceAllocation{{UUID: "GPU-old", Product: "NVIDIA-L20", MemoryMiB: 49152, CoreUnits: 100}}},
				}},
			}})
			client := NewStaticNodeClusterResourceClientWithDashboard(lister, nil, d, states)
			instances, err := client.ListEndpointInstances(context.Background(), cluster, testEndpoint("model", "NVIDIA-L20"))
			if tc.wantErr {
				require.ErrorIs(t, err, d.err)
				return
			}
			require.NoError(t, err)
			require.Len(t, instances, len(tc.want))
			byID := map[string]EndpointInstanceResource{}
			for _, instance := range instances {
				byID[instance.ReplicaID] = instance
			}
			ids := make([]string, 0, len(byID))
			for id := range byID {
				ids = append(ids, id)
			}
			require.ElementsMatch(t, tc.want, ids)
			if first, ok := byID["replica-a"]; ok {
				require.Equal(t, "replica-a", first.InstanceID)
				if tc.moved {
					require.Equal(t, "10.0.0.2", first.NodeID)
					require.Empty(t, first.Devices)
				} else {
					require.Equal(t, "10.0.0.1", first.NodeID)
					require.Equal(t, "GPU-a", first.Devices[0].UUID)
				}
				if tc.unknown {
					require.Nil(t, first.CPUCores)
					require.Nil(t, first.MemoryGiB)
				} else {
					require.Equal(t, 0.25, *first.CPUCores)
					require.Equal(t, 1.0/1024, *first.MemoryGiB)
				}
			}
			if second, ok := byID["replica-b"]; ok {
				require.Equal(t, 0.0, *second.CPUCores)
				require.Equal(t, 0.0, *second.MemoryGiB)
				require.Empty(t, second.Devices)
			}
		})
	}
}
