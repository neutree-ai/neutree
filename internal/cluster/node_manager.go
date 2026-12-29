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

const (
	nodeSchedulerManagedAnnotation      = "neutree.ai/node-scheduler-managed"
	nodeSchedulerManagedAnnotationValue = "true"
)

type nodeManager struct{}

func (manager *nodeManager) Sync(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	return manager.apply(reconcileCtx, nodes, reconcileCtx.Cluster.Spec.Nodes)
}

// Deleting a cluster must leave cordons owned by external maintenance tools in place.
func (manager *nodeManager) Cleanup(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	return manager.apply(reconcileCtx, nodes, nil)
}

func (*nodeManager) apply(
	reconcileCtx *ReconcileContext, nodes []corev1.Node, nodeSpecs []v1.ClusterNodeSpec,
) error {
	desiredUnschedulable := make(map[string]bool, len(nodeSpecs))
	for _, nodeSpec := range nodeSpecs {
		desiredUnschedulable[nodeSpec.Name] = nodeSpec.Disable
	}

	var errs []error

	for index := range nodes {
		node := &nodes[index]
		disable := desiredUnschedulable[node.Name]
		delete(desiredUnschedulable, node.Name)

		// Removing a policy or cordoning just a GPU must not undo an administrator's node drain.
		managed := node.Annotations[nodeSchedulerManagedAnnotation] == nodeSchedulerManagedAnnotationValue
		if !disable && !managed {
			continue
		}

		// An explicit node cordon transfers ownership to Neutree even if the node was already cordoned.
		if disable && managed && node.Spec.Unschedulable {
			continue
		}

		updated := node.DeepCopy()
		updated.Spec.Unschedulable = disable

		if disable {
			metav1.SetMetaDataAnnotation(&updated.ObjectMeta, nodeSchedulerManagedAnnotation, nodeSchedulerManagedAnnotationValue)
		} else {
			delete(updated.Annotations, nodeSchedulerManagedAnnotation)
		}

		ctx, cancel := context.WithTimeout(reconcileCtx.Ctx, managerOperationTimeout)
		err := reconcileCtx.ctrClient.Patch(ctx, updated, client.MergeFrom(node))

		cancel()

		if err != nil {
			errs = append(errs, fmt.Errorf("set node %s unschedulable=%t: %w", node.Name, disable, err))
		}
	}

	for nodeName := range desiredUnschedulable {
		klog.Warningf("Skipping scheduling policy for missing node %s in cluster %s", nodeName, reconcileCtx.Cluster.Key())
	}

	return errors.Join(errs...)
}
