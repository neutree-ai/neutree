package cluster

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

const schedulingTimeout = 30 * time.Second

type nodeManager struct {
	reservedLabels sets.Set[string]
}

type nodeSchedulingStatus struct {
	unschedulable bool
	labels        map[string]string
}

func (manager *nodeManager) Sync(rc *ReconcileContext, nodes []corev1.Node) (map[string]nodeSchedulingStatus, error) {
	return manager.apply(rc, nodes, rc.Cluster.Spec.Nodes)
}

// Cleanup restores scheduling even when resource collection is unavailable.
func (manager *nodeManager) Cleanup(rc *ReconcileContext, nodes []corev1.Node) error {
	_, err := manager.apply(rc, nodes, nil)

	return err
}

func (manager *nodeManager) apply(
	rc *ReconcileContext, nodes []corev1.Node, policies []v1.ClusterNodeSpec,
) (map[string]nodeSchedulingStatus, error) {
	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	targets := make(map[string]v1.ClusterNodeSpec, len(policies))
	for _, policy := range policies {
		targets[policy.Name] = policy
	}

	observed := make(map[string]nodeSchedulingStatus, len(nodes))
	var errs []error

	for index := range nodes {
		node := &nodes[index]
		policy := targets[node.Name]
		delete(targets, node.Name)

		observed[node.Name] = nodeSchedulingStatus{unschedulable: node.Spec.Unschedulable, labels: node.Labels}
		labels := maps.Clone(node.Labels)
		maps.DeleteFunc(labels, func(key, _ string) bool {
			return strings.HasPrefix(key, v1.NodeLabelPrefix) && !manager.reservedLabels.Has(key)
		})

		if labels == nil && len(policy.Labels) > 0 {
			labels = make(map[string]string)
		}

		maps.Copy(labels, policy.Labels)

		if node.Spec.Unschedulable == policy.Disable && maps.Equal(node.Labels, labels) {
			continue
		}

		updated := node.DeepCopy()
		updated.Spec.Unschedulable = policy.Disable
		updated.Labels = labels

		if err := rc.ctrClient.Patch(ctx, updated, client.MergeFrom(node)); err != nil {
			errs = append(errs, fmt.Errorf("apply policy to node %s: %w", node.Name, err))
			continue
		}

		observed[node.Name] = nodeSchedulingStatus{unschedulable: updated.Spec.Unschedulable, labels: updated.Labels}
	}

	for name := range targets {
		klog.Warningf("Skipping scheduling policy for missing node %s in cluster %s", name, rc.Cluster.Key())
	}

	return observed, errors.Join(errs...)
}
