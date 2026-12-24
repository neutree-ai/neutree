package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

var ErrSchedulingPending = errors.New("waiting for scheduling policy synchronization")

type nodeManager struct {
	devices          *deviceManager
	disabled         sets.Set[string]
	needsObservation bool
}

func supportsScheduling(cluster *v1.Cluster) bool {
	return cluster.Status != nil && clusterversion.SupportsCordon(cluster.Status.Version)
}

func newNodeManager(cluster *v1.Cluster, plugins accelerator.PluginProvider) *nodeManager {
	if !supportsScheduling(cluster) {
		return nil
	}

	return &nodeManager{devices: newDeviceManager(plugins)}
}

func (manager *nodeManager) Sync(rc *ReconcileContext) error {
	manager.disabled = sets.New[string]()
	targets := make(map[string][]string)

	for _, policy := range rc.Cluster.Spec.Nodes {
		if policy.Disable {
			manager.disabled.Insert(policy.Name)
		}

		if len(policy.CordonDevices) > 0 {
			targets[policy.Name] = policy.CordonDevices
		}
	}

	manager.needsObservation = len(rc.Cluster.Spec.Nodes) > 0
	nodeErr := manager.syncNodes(rc, manager.disabled)

	if !rc.Cluster.Spec.AcceleratorVirtualizationEnabled() {
		return nodeErr
	}

	deviceErr := manager.devices.sync(rc, targets)
	manager.needsObservation = manager.needsObservation || manager.devices.pending

	return errors.Join(nodeErr, deviceErr)
}

func (manager *nodeManager) CleanupDevices(rc *ReconcileContext) error {
	if !shouldDeleteAcceleratorVirtualizationComponent(rc.Cluster) {
		return nil
	}

	return manager.devices.sync(rc, nil)
}

func (manager *nodeManager) Cleanup(rc *ReconcileContext) error {
	deviceErr := manager.CleanupDevices(rc)
	nodeErr := manager.syncNodes(rc, nil)

	return errors.Join(deviceErr, nodeErr)
}

func (manager *nodeManager) syncNodes(rc *ReconcileContext, disabled sets.Set[string]) error {
	ctx, cancel := context.WithTimeout(rc.Ctx, 30*time.Second)
	defer cancel()

	nodes := &corev1.NodeList{}
	if err := rc.ctrClient.List(ctx, nodes); err != nil {
		return fmt.Errorf("list nodes for scheduling: %w", err)
	}

	var errs []error

	missing := disabled.Clone()

	for index := range nodes.Items {
		node := &nodes.Items[index]
		missing.Delete(node.Name)

		disable := disabled.Has(node.Name)
		if node.Spec.Unschedulable == disable {
			continue
		}

		manager.needsObservation = true

		if err := setNodeScheduling(ctx, rc.ctrClient, node, disable); err != nil {
			errs = append(errs, err)
		}
	}

	for _, name := range sets.List(missing) {
		errs = append(errs, fmt.Errorf("node %s not found", name))
	}

	return errors.Join(errs...)
}

func setNodeScheduling(ctx context.Context, writer client.Client, node *corev1.Node, disable bool) error {
	before := node.DeepCopy()
	node.Spec.Unschedulable = disable
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})

	if err := writer.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("set node %s unschedulable=%t: %w", node.Name, disable, err)
	}

	return nil
}

func (manager *nodeManager) updateResources(resources *v1.ClusterResources) (pending bool) {
	manager.devices.project(resources)

	if manager.devices.pending {
		return true
	}

	for name, node := range resources.NodeResources {
		if node == nil || node.Unschedulable == nil || *node.Unschedulable != manager.disabled.Has(name) {
			return true
		}
	}

	for name := range manager.disabled {
		if resources.NodeResources[name] == nil {
			return true
		}
	}

	return false
}
