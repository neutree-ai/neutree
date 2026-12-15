package resource

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
	"github.com/neutree-ai/neutree/internal/ray/rayserve"
)

func (c *StaticNodeResourceClient) listEndpointActors(ctx context.Context) (map[string]*EndpointInstanceResource, error) {
	if c.dashboard == nil {
		return nil, errors.New("Ray dashboard is unavailable")
	}

	nodes, err := c.dashboard.ListNodes()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve Ray Actor nodes: %w", err)
	}

	nodeIPs := make(map[string]string, len(nodes))

	for _, node := range nodes {
		if node.Raylet.State == v1.AliveNodeState {
			nodeIPs[node.Raylet.NodeID] = node.IP
		}
	}

	byActor := make(map[string]*EndpointInstanceResource, len(c.actorStates))
	var failures []error

	for _, id := range slices.Sorted(maps.Keys(c.actorStates)) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		actor, err := rayserve.ActorByID(c.dashboard, id)
		if err != nil {
			failures = append(failures, fmt.Errorf("failed to read Actor %s: %w", id, err))
			continue
		}
		// Serve readiness does not release an Actor's allocation; liveness defines held resources.
		if actor == nil || actor.State != "ALIVE" || strings.HasSuffix(strings.ToLower(actor.ClassName), ":controller") {
			continue
		}

		nodeIP := nodeIPs[actor.NodeID]
		if nodeIP == "" {
			failures = append(failures, fmt.Errorf("node %s is unavailable for Actor %s", actor.NodeID, id))
			continue
		}

		replicaID := dashboard.ReplicaShortIDFromActor(actor)
		instance := EndpointInstanceResource{InstanceID: replicaID, ReplicaID: replicaID, NodeID: nodeIP}

		if actor.RequiredResources != nil {
			cpu := actor.RequiredResources["CPU"]
			memory := actor.RequiredResources["memory"] / BytesPerGiB
			instance.CPUCores = &cpu
			instance.MemoryGiB = &memory
		}

		byActor[id] = &instance
	}

	return byActor, errors.Join(failures...)
}
