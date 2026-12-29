package cluster

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type devicePlugin struct {
	matcher accelerator.NodeMatcher
	cordon  accelerator.DeviceCordon
}

type deviceManager struct {
	plugins map[string]devicePlugin
}

func newDeviceManager(provider accelerator.PluginProvider) deviceManager {
	plugins := make(map[string]devicePlugin)

	for _, acceleratorType := range provider.SupportPlugins() {
		plugin, _ := provider.GetPlugin(acceleratorType)
		cordon, hasDeviceCordon := plugin.(accelerator.DeviceCordon)
		matcher, hasNodeMatcher := plugin.(accelerator.NodeMatcher)

		if hasDeviceCordon && hasNodeMatcher {
			plugins[acceleratorType] = devicePlugin{
				matcher: matcher,
				cordon:  cordon,
			}
		}
	}

	return deviceManager{plugins: plugins}
}

func (manager deviceManager) matchNodes(nodes []corev1.Node) (map[string]string, error) {
	// A device can be restricted by only one scheduler. Resolve ownership for
	// every node before changing any cordons.
	nodeAccelerators := make(map[string]string)

	for acceleratorType, plugin := range manager.plugins {
		for index := range nodes {
			node := &nodes[index]
			if !plugin.matcher.MatchNode(node.Labels) {
				continue
			}

			if otherType, matched := nodeAccelerators[node.Name]; matched {
				return nil, fmt.Errorf("multiple accelerator plugins match node %s: %s and %s", node.Name, otherType, acceleratorType)
			}

			nodeAccelerators[node.Name] = acceleratorType
		}
	}

	return nodeAccelerators, nil
}

func (manager deviceManager) Sync(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	if !reconcileCtx.Cluster.Spec.AcceleratorVirtualizationEnabled() {
		return manager.Cleanup(reconcileCtx, nodes)
	}

	nodeAccelerators, err := manager.matchNodes(nodes)
	if err != nil {
		return err
	}

	cordonDevicesByNode := make(map[string][]string, len(reconcileCtx.Cluster.Spec.Nodes))
	for _, nodeSpec := range reconcileCtx.Cluster.Spec.Nodes {
		cordonDevicesByNode[nodeSpec.Name] = nodeSpec.CordonDevices
	}

	cordonCtx := &accelerator.DeviceCordonContext{Cluster: reconcileCtx.Cluster, Client: reconcileCtx.ctrClient}
	var errs []error

	// Include nodes removed from the policy so their devices can accept new workloads again.
	for index := range nodes {
		node := &nodes[index]
		nodeName := node.Name

		acceleratorType, matched := nodeAccelerators[nodeName]
		if !matched {
			continue
		}

		// A missing or incomplete inventory cannot confirm that a device was removed.
		devices, err := resourceparser.ParseDeviceAnnotations(node.Annotations)
		if err != nil {
			errs = append(errs, fmt.Errorf("read device inventory on node %s: %w", nodeName, err))
			continue
		}

		if len(devices) == 0 {
			errs = append(errs, fmt.Errorf("waiting for Node Agent to report accelerator devices on node %s in %s", nodeName, resourceparser.NeutreeAcceleratorDevicesAnnotation))
			continue
		}

		present := sets.New[string]()
		for _, device := range devices {
			present.Insert(device.UUID)
		}

		configured := sets.New(cordonDevicesByNode[nodeName]...)
		for _, id := range sets.List(configured.Difference(present)) {
			klog.Warningf("Skipping missing device %s on node %s in cluster %s", id, nodeName, reconcileCtx.Cluster.Key())
		}

		desired := configured.Intersection(present)

		provider := manager.plugins[acceleratorType].cordon

		if err := applyDeviceCordons(reconcileCtx.Ctx, cordonCtx, provider, nodeName, desired); err != nil {
			errs = append(errs, fmt.Errorf("sync device cordons on node %s: %w", nodeName, err))
		}
	}

	return errors.Join(errs...)
}

func applyDeviceCordons(
	parent context.Context, cordonCtx *accelerator.DeviceCordonContext, provider accelerator.DeviceCordon,
	nodeName string, desiredDeviceIDs sets.Set[string],
) error {
	// A slow scheduler on one node must not consume the time available to other nodes.
	ctx, cancel := context.WithTimeout(parent, managerOperationTimeout)
	defer cancel()

	cordonedDeviceIDs, err := provider.DeviceCordonStatus(ctx, cordonCtx, nodeName)
	if err != nil {
		return err
	}

	if desiredDeviceIDs.Equal(sets.New(cordonedDeviceIDs...)) {
		return nil
	}

	_, err = provider.SetDeviceCordons(ctx, cordonCtx, nodeName, sets.List(desiredDeviceIDs))

	return err
}

// Release all matching nodes without requiring a policy or Node Agent inventory.
func (manager deviceManager) Cleanup(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	nodeAccelerators, err := manager.matchNodes(nodes)
	if err != nil {
		return err
	}

	cordonCtx := &accelerator.DeviceCordonContext{Cluster: reconcileCtx.Cluster, Client: reconcileCtx.ctrClient}
	var errs []error

	for nodeName, acceleratorType := range nodeAccelerators {
		provider := manager.plugins[acceleratorType].cordon
		if err := applyDeviceCordons(reconcileCtx.Ctx, cordonCtx, provider, nodeName, nil); err != nil {
			errs = append(errs, fmt.Errorf("clear %s device cordons on node %s: %w", acceleratorType, nodeName, err))
		}
	}

	return errors.Join(errs...)
}
