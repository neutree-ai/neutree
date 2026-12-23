package cluster

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
)

func syncNodeCordons(reconcileCtx *ReconcileContext, cleanup bool) map[string]string {
	cluster := reconcileCtx.Cluster
	if cluster.Status == nil || !clusterversion.SupportsCordon(cluster.Status.Version) {
		return nil
	}

	desired := make(map[string]bool)

	if !cleanup && cluster.Spec != nil && cluster.Spec.Nodes != nil {
		for _, policy := range *cluster.Spec.Nodes {
			if policy.Disable {
				desired[policy.Name] = true
			}
		}
	}

	ctx, cancel := context.WithTimeout(reconcileCtx.Ctx, 30*time.Second)
	defer cancel()

	nodes := &corev1.NodeList{}
	if err := reconcileCtx.ctrClient.List(ctx, nodes); err != nil {
		return map[string]string{"*": fmt.Sprintf("list nodes for scheduling: %v", err)}
	}

	failures := make(map[string]string)

	for index := range nodes.Items {
		node := &nodes.Items[index]
		disable := desired[node.Name]
		delete(desired, node.Name)

		if node.Spec.Unschedulable == disable {
			continue
		}

		before := node.DeepCopy()
		node.Spec.Unschedulable = disable
		patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})

		if err := reconcileCtx.ctrClient.Patch(ctx, node, patch); err != nil {
			failures[node.Name] = fmt.Sprintf("set unschedulable=%t: %v", disable, err)
			continue
		}

		klog.Infof("Cluster %s set node %s unschedulable=%t", cluster.Key(), node.Name, disable)
	}

	for name := range desired {
		failures[name] = "node not found"
	}

	return failures
}

func (c *NativeKubernetesClusterReconciler) reconcileNodeResources(reconcileCtx *ReconcileContext) *v1.ClusterResources {
	cluster := reconcileCtx.Cluster
	if cluster.Status == nil {
		cluster.Status = &v1.ClusterStatus{}
	}

	failures := syncNodeCordons(reconcileCtx, false)

	resources, err := c.calculateResources(reconcileCtx)
	if err != nil {
		if failures == nil {
			failures = make(map[string]string)
		}

		refreshError := fmt.Sprintf("refresh node resources: %v", err)
		if previous := failures["*"]; previous != "" {
			refreshError = previous + "; " + refreshError
		}

		failures["*"] = refreshError

		if cluster.Status.ResourceInfo == nil {
			cluster.Status.ResourceInfo = &v1.ClusterResources{}
		}
	} else {
		cluster.Status.ResourceInfo = resources
	}

	cluster.Status.ResourceInfo.NodeCordonErrors = failures
	if len(failures) > 0 {
		klog.Errorf("Cluster %s node scheduling errors: %v", cluster.Key(), failures)
	}

	return resources
}
