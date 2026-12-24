package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

const schedulingTimeout = 30 * time.Second

type nodeManager struct{}

func (manager *nodeManager) Sync(rc *ReconcileContext, nodes []corev1.Node) error {
	var resources map[string]*v1.NodeResourceStatus
	if rc.Cluster.Status != nil && rc.Cluster.Status.ResourceInfo != nil {
		resources = rc.Cluster.Status.ResourceInfo.NodeResources
	}

	return manager.apply(rc, nodes, rc.Cluster.Spec.Nodes, resources)
}

func (manager *nodeManager) Cleanup(rc *ReconcileContext, nodes []corev1.Node) error {
	return manager.apply(rc, nodes, nil, nil)
}

func (*nodeManager) apply(rc *ReconcileContext, nodes []corev1.Node, policies []v1.ClusterNodeSpec, resources map[string]*v1.NodeResourceStatus) error {
	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	targets := make(map[string]bool, len(policies))
	for _, policy := range policies {
		targets[policy.Name] = policy.Disable
	}

	var errs []error

	for index := range nodes {
		node := &nodes[index]
		disable := targets[node.Name]
		delete(targets, node.Name)

		status := resources[node.Name]
		observed := node.Spec.Unschedulable

		if status != nil && status.Unschedulable != nil {
			observed = *status.Unschedulable
		}

		if observed == disable {
			continue
		}

		if err := setNodeScheduling(ctx, rc.ctrClient, node, disable); err != nil {
			errs = append(errs, err)
		}

		if status != nil {
			status.Unschedulable = ptr.To(node.Spec.Unschedulable)
		}
	}

	for name := range targets {
		klog.Warningf("Skipping scheduling policy for missing node %s in cluster %s", name, rc.Cluster.Key())
	}

	return errors.Join(errs...)
}

func setNodeScheduling(ctx context.Context, writer client.Client, node *corev1.Node, disable bool) error {
	updated := node.DeepCopy()
	updated.Spec.Unschedulable = disable
	patch := client.MergeFromWithOptions(node, client.MergeFromWithOptimisticLock{})

	if err := writer.Patch(ctx, updated, patch); err != nil {
		return fmt.Errorf("set node %s unschedulable=%t: %w", node.Name, disable, err)
	}

	*node = *updated
	if node.Spec.Unschedulable != disable {
		return fmt.Errorf("node %s did not retain unschedulable=%t after update", node.Name, disable)
	}

	return nil
}
