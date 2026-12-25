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

		observed[node.Name] = node.Spec.Unschedulable
		if observed[node.Name] == disable {
			continue
		}

		// Device annotations may have changed in this pass. Patch only the field we own.
		updated := node.DeepCopy()
		updated.Spec.Unschedulable = disable

		if err := rc.ctrClient.Patch(ctx, updated, client.MergeFrom(node)); err != nil {
			errs = append(errs, fmt.Errorf("set node %s unschedulable=%t: %w", node.Name, disable, err))
			continue
		}

		observed[node.Name] = updated.Spec.Unschedulable
	}

	for name := range targets {
		klog.Warningf("Skipping scheduling policy for missing node %s in cluster %s", name, rc.Cluster.Key())
	}

	return observed, errors.Join(errs...)
}
