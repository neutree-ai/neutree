package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
)

var ErrSchedulingPending = errors.New("waiting for scheduling policy synchronization")

type nodeManager struct {
	targets map[string]v1.ClusterNodeSpec
	resume  []string
}

func supportsScheduling(cluster *v1.Cluster) bool {
	return cluster.Status != nil && clusterversion.SupportsCordon(cluster.Status.Version)
}

func newNodeManager(cluster *v1.Cluster, cleanup bool) *nodeManager {
	if !supportsScheduling(cluster) {
		return nil
	}

	manager := &nodeManager{targets: make(map[string]v1.ClusterNodeSpec)}

	if !cleanup && cluster.Spec != nil {
		for _, policy := range cluster.Spec.Nodes {
			manager.targets[policy.Name] = policy
		}
	}

	return manager
}

func (manager *nodeManager) restrict(rc *ReconcileContext) error {
	ctx, cancel := context.WithTimeout(rc.Ctx, 30*time.Second)
	defer cancel()

	nodes := &corev1.NodeList{}
	if err := rc.ctrClient.List(ctx, nodes); err != nil {
		return fmt.Errorf("list nodes for scheduling: %w", err)
	}

	var errs []error
	found := make(map[string]bool, len(nodes.Items))

	for index := range nodes.Items {
		node := &nodes.Items[index]
		found[node.Name] = true

		if manager.targets[node.Name].Disable {
			if err := setNodeScheduling(ctx, rc.ctrClient, node, true); err != nil {
				errs = append(errs, err)
			}
		} else if node.Spec.Unschedulable {
			manager.resume = append(manager.resume, node.Name)
		}
	}

	for name, policy := range manager.targets {
		if policy.Disable && !found[name] {
			errs = append(errs, fmt.Errorf("node %s not found", name))
		}
	}

	return errors.Join(errs...)
}

func (manager *nodeManager) restore(rc *ReconcileContext, devices *deviceManager) error {
	ctx, cancel := context.WithTimeout(rc.Ctx, 30*time.Second)
	defer cancel()

	var errs []error

	for _, name := range manager.resume {
		if len(manager.targets[name].CordonDevices) > 0 && !devices.confirmed[name] {
			continue
		}

		node := &corev1.Node{}
		if err := rc.ctrClient.Get(ctx, client.ObjectKey{Name: name}, node); err != nil {
			errs = append(errs, fmt.Errorf("get node %s for scheduling: %w", name, err))
			continue
		}

		if err := setNodeScheduling(ctx, rc.ctrClient, node, false); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func setNodeScheduling(ctx context.Context, writer client.Client, node *corev1.Node, disable bool) error {
	if node.Spec.Unschedulable == disable {
		return nil
	}

	before := node.DeepCopy()
	node.Spec.Unschedulable = disable
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})

	if err := writer.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("set node %s unschedulable=%t: %w", node.Name, disable, err)
	}

	return nil
}

func (manager *nodeManager) pending(resources *v1.ClusterResources) bool {
	for name, node := range resources.NodeResources {
		if node == nil || node.Unschedulable == nil || *node.Unschedulable != manager.targets[name].Disable {
			return true
		}
	}

	for name, policy := range manager.targets {
		if policy.Disable && resources.NodeResources[name] == nil {
			return true
		}
	}

	return false
}
