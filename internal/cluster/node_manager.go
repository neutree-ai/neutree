package cluster

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

const nodeSchedulerManagedAnnotation = "neutree.ai/node-scheduler-managed"

type nodeManager struct{}

// Sync returns the observed scheduling flags without changing the input nodes or cluster status.
func (manager *nodeManager) Sync(reconcileCtx *ReconcileContext, nodes []corev1.Node) (map[string]bool, error) {
	return manager.apply(reconcileCtx, nodes, reconcileCtx.Cluster.Spec.Nodes)
}

// Cleanup releases only Neutree-managed cordons, without relying on resource collection.
func (manager *nodeManager) Cleanup(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	_, err := manager.apply(reconcileCtx, nodes, nil)

	return err
}

func (*nodeManager) apply(
	reconcileCtx *ReconcileContext, nodes []corev1.Node, nodeSpecs []v1.ClusterNodeSpec,
) (map[string]bool, error) {
	desiredUnschedulable := make(map[string]bool, len(nodeSpecs))
	for _, nodeSpec := range nodeSpecs {
		desiredUnschedulable[nodeSpec.Name] = nodeSpec.Disable
	}

	actualUnschedulable := make(map[string]bool, len(nodes))
	var errs []error

	for index := range nodes {
		node := &nodes[index]
		disable := desiredUnschedulable[node.Name]
		delete(desiredUnschedulable, node.Name)

		actualUnschedulable[node.Name] = node.Spec.Unschedulable

		// Device-only policies and policy removal must not release external node cordons.
		managed := node.Annotations[nodeSchedulerManagedAnnotation] == "true"
		if !disable && !managed {
			continue
		}

		// An explicit node cordon also requires the ownership annotation for cleanup.
		if disable && managed && node.Spec.Unschedulable {
			continue
		}

		updated := node.DeepCopy()
		updated.Spec.Unschedulable = disable

		if disable {
			metav1.SetMetaDataAnnotation(&updated.ObjectMeta, nodeSchedulerManagedAnnotation, "true")
		} else {
			delete(updated.Annotations, nodeSchedulerManagedAnnotation)
		}

		ctx, cancel := context.WithTimeout(reconcileCtx.Ctx, managerOperationTimeout)
		err := reconcileCtx.ctrClient.Patch(ctx, updated, client.MergeFrom(node))

		cancel()

		if err != nil {
			errs = append(errs, fmt.Errorf("set node %s unschedulable=%t: %w", node.Name, disable, err))
			continue
		}

		actualUnschedulable[node.Name] = updated.Spec.Unschedulable
	}

	for nodeName := range desiredUnschedulable {
		klog.Warningf("Skipping scheduling policy for missing node %s in cluster %s", nodeName, reconcileCtx.Cluster.Key())
	}

	return actualUnschedulable, errors.Join(errs...)
}
