package resource

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/ray/dashboard"
	"github.com/neutree-ai/neutree/internal/ray/rayserve"
)

func (c *StaticNodeResourceClient) listEndpointActors(ctx context.Context) ([]EndpointInstanceResource, []string, error) {
	if c.dashboard == nil {
		return nil, nil, fmt.Errorf("Ray dashboard is unavailable")
	}

	nodes, err := c.dashboard.ListNodes()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to resolve Ray Actor nodes: %w", err)
	}

	nodeIPs := make(map[string]string, len(nodes))

	for _, node := range nodes {
		if node.Raylet.State == v1.AliveNodeState {
			nodeIPs[node.Raylet.NodeID] = node.IP
		}
	}

	ids := make([]string, 0, len(c.actorStates))

	for id := range c.actorStates {
		ids = append(ids, id)
	}

	sort.Strings(ids)

	instances := make([]EndpointInstanceResource, 0, len(ids))
	actorIDs := make([]string, 0, len(ids))
	var failures []error

	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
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

		instances = append(instances, instance)

		actorIDs = append(actorIDs, id)
	}

	return instances, actorIDs, errors.Join(failures...)
}
