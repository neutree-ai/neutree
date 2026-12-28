package cluster

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

type nodeManager struct{}

// Sync returns the observed scheduling flags without changing the input nodes or cluster status.
func (manager *nodeManager) Sync(reconcileCtx *ReconcileContext, nodes []corev1.Node) (map[string]bool, error) {
	return manager.apply(reconcileCtx, nodes, reconcileCtx.Cluster.Spec.Nodes)
}

// Cleanup restores scheduling even when resource collection is unavailable.
func (manager *nodeManager) Cleanup(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	_, err := manager.apply(reconcileCtx, nodes, nil)

	return err
}

func (*nodeManager) apply(
	reconcileCtx *ReconcileContext, nodes []corev1.Node, nodeSpecs []v1.ClusterNodeSpec,
) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(reconcileCtx.Ctx, managerOperationTimeout)
	defer cancel()

	desiredUnschedulable := make(map[string]bool, len(nodeSpecs))
	for _, nodeSpec := range nodeSpecs {
		desiredUnschedulable[nodeSpec.Name] = nodeSpec.Disable
	}

	actualUnschedulable := make(map[string]bool, len(nodes))
	var errs []error

	// A policy removed from the spec restores the default schedulable state.
	for index := range nodes {
		node := &nodes[index]
		unschedulable := desiredUnschedulable[node.Name]
		delete(desiredUnschedulable, node.Name)

		actualUnschedulable[node.Name] = node.Spec.Unschedulable
		if actualUnschedulable[node.Name] == unschedulable {
			continue
		}

		// Device annotations may have changed in this pass. Patch only the field we own.
		updated := node.DeepCopy()
		updated.Spec.Unschedulable = unschedulable

		if err := reconcileCtx.ctrClient.Patch(ctx, updated, client.MergeFrom(node)); err != nil {
			errs = append(errs, fmt.Errorf("set node %s unschedulable=%t: %w", node.Name, unschedulable, err))
			continue
		}

		actualUnschedulable[node.Name] = updated.Spec.Unschedulable
	}

	for nodeName := range desiredUnschedulable {
		klog.Warningf("Skipping scheduling policy for missing node %s in cluster %s", nodeName, reconcileCtx.Cluster.Key())
	}

	return actualUnschedulable, errors.Join(errs...)
}
