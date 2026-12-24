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
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type nodeManager struct {
	devices *deviceManager
}

func newNodeManager(plugins accelerator.PluginProvider) *nodeManager {
	return &nodeManager{devices: newDeviceManager(plugins)}
}

func (manager *nodeManager) requiresResources(cluster *v1.Cluster, nodes *corev1.NodeList) bool {
	if !clusterversion.SchedulingPolicy.Supports(cluster) {
		return false
	}

	if nodes == nil || len(cluster.Spec.Nodes) > 0 {
		return true
	}

	if previous := cluster.Status.ResourceInfo; previous != nil {
		for _, status := range previous.NodeResources {
			if status == nil {
				continue
			}

			if status.Unschedulable != nil && *status.Unschedulable {
				return true
			}

			for _, device := range status.Devices {
				if device != nil && device.Usable != nil && !*device.Usable {
					return true
				}
			}
		}
	}

	return false
}

func (manager *nodeManager) Sync(rc *ReconcileContext, nodes []corev1.Node, resources map[string]*v1.NodeResourceStatus) error {
	if !clusterversion.SchedulingPolicy.Supports(rc.Cluster) {
		return nil
	}

	ctx, cancel := context.WithTimeout(rc.Ctx, 30*time.Second)
	defer cancel()

	targets := make(map[string]v1.ClusterNodeSpec, len(rc.Cluster.Spec.Nodes))
	for _, policy := range rc.Cluster.Spec.Nodes {
		targets[policy.Name] = policy
	}

	var errs []error

	for index := range nodes {
		node := &nodes[index]
		policy := targets[node.Name]
		delete(targets, node.Name)

		status := resources[node.Name]

		if nodeErr := setNodeScheduling(ctx, rc.ctrClient, node, policy.Disable); nodeErr != nil {
			errs = append(errs, nodeErr)
		} else if status != nil && status.Unschedulable != nil {
			*status.Unschedulable = node.Spec.Unschedulable
		}

		var devices []*v1.DeviceResource
		if status != nil {
			devices = status.Devices
		} else if resources == nil && len(policy.CordonDevices) > 0 {
			continue
		}

		target := deviceCordonContext(rc, node)
		if deviceErr := manager.devices.sync(ctx, target, devices, policy.CordonDevices); deviceErr != nil {
			errs = append(errs, deviceErr)
		}
	}

	for name, policy := range targets {
		if policy.Disable || len(policy.CordonDevices) > 0 {
			errs = append(errs, fmt.Errorf("node %s not found", name))
		}
	}

	return errors.Join(errs...)
}

func deviceCordonContext(rc *ReconcileContext, node *corev1.Node) *accelerator.DeviceCordonContext {
	return &accelerator.DeviceCordonContext{
		Cluster: rc.Cluster, Client: rc.ctrClient, NodeName: node.Name,
		Labels: node.Labels, Annotations: node.Annotations,
	}
}

func (manager *nodeManager) CleanupDevices(rc *ReconcileContext) error {
	return manager.cleanup(rc, false)
}

func (manager *nodeManager) Cleanup(rc *ReconcileContext) error {
	return manager.cleanup(rc, true)
}

func (manager *nodeManager) cleanup(rc *ReconcileContext, restoreNodes bool) error {
	clearDevices := shouldDeleteAcceleratorVirtualizationComponent(rc.Cluster)
	if !clusterversion.SchedulingPolicy.Supports(rc.Cluster) || (!restoreNodes && !clearDevices) {
		return nil
	}

	ctx, cancel := context.WithTimeout(rc.Ctx, 30*time.Second)
	defer cancel()

	nodes := &corev1.NodeList{}
	if err := rc.ctrClient.List(ctx, nodes); err != nil {
		return fmt.Errorf("list nodes for scheduling cleanup: %w", err)
	}

	var errs []error

	for index := range nodes.Items {
		node := &nodes.Items[index]
		if restoreNodes {
			if err := setNodeScheduling(ctx, rc.ctrClient, node, false); err != nil {
				errs = append(errs, err)
			}
		}

		if clearDevices {
			target := deviceCordonContext(rc, node)
			target.Cleanup = true

			if err := manager.devices.cleanup(ctx, target); err != nil {
				errs = append(errs, err)
			}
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

	if node.Spec.Unschedulable != disable {
		return fmt.Errorf("node %s did not retain unschedulable=%t after update", node.Name, disable)
	}

	return nil
}
