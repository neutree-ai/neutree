package resource

import (
	"context"
	"errors"
	"fmt"
	"strings"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/ray/rayserve"
)

func (c *StaticNodeResourceClient) populateEndpointHostResources(
	ctx context.Context,
	instances []EndpointInstanceResource,
	actorIDs []string,
) ([]EndpointInstanceResource, []string, error) {
	byActor := make(map[string]int, len(actorIDs))

	for i, id := range actorIDs {
		if id != "" {
			byActor[id] = i
		}
	}

	var nodeIPs map[string]string
	var failures []error

	for name, deployment := range c.appStatus.Deployments {
		for _, replica := range deployment.Replicas {
			if replica.ActorID == "" {
				continue
			}

			index, exists := byActor[replica.ActorID]
			// The standard ingress Controller is not an inference replica; existing device owners still get host fields.
			if !exists && strings.EqualFold(name, "controller") {
				continue
			}

			if err := ctx.Err(); err != nil {
				return instances, actorIDs, errors.Join(append(failures, err)...)
			}

			actor, err := rayserve.ActorByID(c.dashboard, replica.ActorID)
			if err != nil {
				failures = append(failures, fmt.Errorf("failed to read allocation for actor %s: %w", replica.ActorID, err))
				continue
			}

			if actor == nil || actor.State != "ALIVE" || actor.NodeID == "" {
				continue
			}

			if !exists {
				if nodeIPs == nil {
					nodeIPs = make(map[string]string)

					nodes, err := c.dashboard.ListNodes()
					if err != nil {
						failures = append(failures, fmt.Errorf("failed to resolve Ray allocation nodes: %w", err))
						continue
					}

					for _, node := range nodes {
						if node.Raylet.State == v1.AliveNodeState {
							nodeIPs[node.Raylet.NodeID] = node.IP
						}
					}
				}

				nodeIP := nodeIPs[actor.NodeID]
				if nodeIP == "" {
					failures = append(failures, fmt.Errorf("node %s is unavailable for actor %s", actor.NodeID, actor.ActorID))
					continue
				}

				replicaID := replica.ReplicaID
				if replicaID == "" {
					replicaID = actor.ActorID
				}

				index = len(instances)
				byActor[actor.ActorID] = index

				instances = append(instances, EndpointInstanceResource{InstanceID: replicaID, ReplicaID: replicaID, NodeID: nodeIP})

				actorIDs = append(actorIDs, actor.ActorID)
			}

			if actor.RequiredResources != nil {
				cpu := actor.RequiredResources["CPU"]
				memory := actor.RequiredResources["memory"] / BytesPerGiB
				instances[index].CPUCores = &cpu
				instances[index].MemoryGiB = &memory
			}
		}
	}

	return instances, actorIDs, errors.Join(failures...)
}
