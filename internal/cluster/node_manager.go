package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

const schedulingTimeout = 30 * time.Second

type nodeManager struct{}

// Sync returns the observed scheduling flags without changing the input nodes or cluster status.
func (manager *nodeManager) Sync(rc *ReconcileContext, nodes []corev1.Node) (map[string]bool, error) {
	return manager.apply(rc, nodes, rc.Cluster.Spec.Nodes)
}

// Cleanup restores scheduling even when resource collection is unavailable.
func (manager *nodeManager) Cleanup(rc *ReconcileContext, nodes []corev1.Node) error {
	_, err := manager.apply(rc, nodes, nil)

	return err
}

func (*nodeManager) apply(
	rc *ReconcileContext, nodes []corev1.Node, policies []v1.ClusterNodeSpec,
) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	targets := make(map[string]bool, len(policies))
	for _, policy := range policies {
		targets[policy.Name] = policy.Disable
	}

	observed := make(map[string]bool, len(nodes))
	var errs []error

	// A policy removed from the spec restores the default schedulable state.
	for index := range nodes {
		node := &nodes[index]
		disable := targets[node.Name]
		delete(targets, node.Name)

		// Compare against the same node version used for the optimistic patch.
		observed[node.Name] = node.Spec.Unschedulable
		if observed[node.Name] == disable {
			continue
		}

		actual, err := setNodeScheduling(ctx, rc.ctrClient, node, disable)
		if err != nil {
			errs = append(errs, err)
		}

		observed[node.Name] = actual
	}

	for name := range targets {
		klog.Warningf("Skipping scheduling policy for missing node %s in cluster %s", name, rc.Cluster.Key())
	}

	return observed, errors.Join(errs...)
}

func setNodeScheduling(ctx context.Context, writer client.Client, node *corev1.Node, disable bool) (bool, error) {
	updated := node.DeepCopy()
	updated.Spec.Unschedulable = disable
	patch := client.MergeFromWithOptions(node, client.MergeFromWithOptimisticLock{})

	if err := writer.Patch(ctx, updated, patch); err != nil {
		return node.Spec.Unschedulable, fmt.Errorf("set node %s unschedulable=%t: %w", node.Name, disable, err)
	}

	if updated.Spec.Unschedulable != disable {
		return updated.Spec.Unschedulable, fmt.Errorf("node %s did not retain unschedulable=%t after update", node.Name, disable)
	}

	return updated.Spec.Unschedulable, nil
}
