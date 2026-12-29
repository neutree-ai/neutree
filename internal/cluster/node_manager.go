package cluster

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

const (
	nodeSchedulerManagedAnnotation      = "neutree.ai/node-scheduler-managed"
	nodeSchedulerManagedAnnotationValue = "true"
)

type nodeManager struct {
	reservedLabelKeys sets.Set[string]
}

func (manager *nodeManager) Sync(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	return manager.apply(reconcileCtx, nodes, reconcileCtx.Cluster.Spec.Nodes)
}

// Deleting a cluster must leave cordons owned by external maintenance tools in place.
func (manager *nodeManager) Cleanup(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	return manager.apply(reconcileCtx, nodes, nil)
}

func (manager *nodeManager) apply(
	reconcileCtx *ReconcileContext, nodes []corev1.Node, nodeSpecs []v1.ClusterNodeSpec,
) error {
	nodeSpecsByName := make(map[string]v1.ClusterNodeSpec, len(nodeSpecs))
	for _, nodeSpec := range nodeSpecs {
		nodeSpecsByName[nodeSpec.Name] = nodeSpec
	}

	var errs []error

	for index := range nodes {
		node := &nodes[index]
		nodeSpec := nodeSpecsByName[node.Name]
		delete(nodeSpecsByName, node.Name)

		// Removing a policy or cordoning just a GPU must not undo an administrator's node drain.
		disable := nodeSpec.Disable
		managed := node.Annotations[nodeSchedulerManagedAnnotation] == nodeSchedulerManagedAnnotationValue
		cordonChanged := disable != managed || (disable && !node.Spec.Unschedulable)

		labels := manager.desiredNodeLabels(node.Labels, nodeSpec.Labels)
		if !cordonChanged && maps.Equal(node.Labels, labels) {
			continue
		}

		updated := node.DeepCopy()
		updated.Labels = labels

		// An explicit node cordon transfers ownership to Neutree even if the node was already cordoned.
		if disable {
			updated.Spec.Unschedulable = true
			metav1.SetMetaDataAnnotation(&updated.ObjectMeta, nodeSchedulerManagedAnnotation, nodeSchedulerManagedAnnotationValue)
		} else if managed {
			updated.Spec.Unschedulable = false
			delete(updated.Annotations, nodeSchedulerManagedAnnotation)
		}

		ctx, cancel := context.WithTimeout(reconcileCtx.Ctx, managerOperationTimeout)
		err := reconcileCtx.ctrClient.Patch(ctx, updated, client.MergeFrom(node))

		cancel()

		if err != nil {
			errs = append(errs, fmt.Errorf("apply configuration to node %s: %w", node.Name, err))
		}
	}

	for nodeName := range nodeSpecsByName {
		klog.Warningf("Skipping scheduling policy for missing node %s in cluster %s", nodeName, reconcileCtx.Cluster.Key())
	}

	return errors.Join(errs...)
}

func (manager *nodeManager) desiredNodeLabels(current, configured map[string]string) map[string]string {
	labels := make(map[string]string, len(current))

	for key, value := range current {
		if !strings.HasPrefix(key, v1.ManagedNodeLabelPrefix) || manager.reservedLabelKeys.Has(key) {
			labels[key] = value
		}
	}

	maps.Copy(labels, configured)

	return labels
}
