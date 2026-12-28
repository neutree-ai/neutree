package cluster

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type devicePlugin struct {
	matcher       accelerator.NodeMatcher
	cordon        accelerator.DeviceCordon
	compatibility accelerator.FeatureCompatibility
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
		capabilities, hasCapabilities := plugin.(accelerator.CapabilityProvider)

		if hasDeviceCordon && hasNodeMatcher && hasCapabilities {
			plugins[acceleratorType] = devicePlugin{
				matcher:       matcher,
				cordon:        cordon,
				compatibility: capabilities.Capabilities()[accelerator.FeatureDeviceCordon],
			}
		}
	}

	return deviceManager{plugins: plugins}
}

func (manager deviceManager) matchNodes(nodes []corev1.Node, nodeResources map[string]*v1.NodeResourceStatus) (map[string]string, error) {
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

			// Discovery can start after resource collection. Without an inventory,
			// treating every device as removed would clear all existing cordons.
			nodeResource := nodeResources[node.Name]
			if nodeResource == nil || len(nodeResource.Devices) == 0 {
				return nil, fmt.Errorf("waiting for device inventory on node %s", node.Name)
			}

			nodeAccelerators[node.Name] = acceleratorType
		}
	}

	return nodeAccelerators, nil
}

// Sync reports which devices are actually cordoned. A missing node entry leaves
// prior restrictions in effect; only a confirmed empty set means all devices
// are schedulable. A nil set means the scheduler does not manage the node.
func (manager deviceManager) Sync(
	reconcileCtx *ReconcileContext, nodes []corev1.Node, nodeResources map[string]*v1.NodeResourceStatus,
) (map[string]sets.Set[string], error) {
	nodeAccelerators, err := manager.matchNodes(nodes, nodeResources)
	if err != nil {
		return nil, err
	}

	cordonDevicesByNode := make(map[string][]string, len(reconcileCtx.Cluster.Spec.Nodes))
	for _, nodeSpec := range reconcileCtx.Cluster.Spec.Nodes {
		cordonDevicesByNode[nodeSpec.Name] = nodeSpec.CordonDevices
	}

	cordonCtx := &accelerator.DeviceCordonContext{Cluster: reconcileCtx.Cluster, Client: reconcileCtx.ctrClient}
	observed := make(map[string]sets.Set[string], len(nodeAccelerators))
	var errs []error

	// Include nodes removed from the policy so their devices can accept new workloads again.
	for nodeName, acceleratorType := range nodeAccelerators {
		present := sets.New[string]()
		for _, device := range nodeResources[nodeName].Devices {
			present.Insert(device.UUID)
		}

		configured := sets.New(cordonDevicesByNode[nodeName]...)
		for _, id := range sets.List(configured.Difference(present)) {
			klog.Warningf("Skipping missing device %s on node %s in cluster %s", id, nodeName, reconcileCtx.Cluster.Key())
		}

		desired := configured.Intersection(present)

		provider := manager.plugins[acceleratorType].cordon

		actualCordons, err := applyDeviceCordons(reconcileCtx.Ctx, cordonCtx, provider, nodeName, desired)
		if err != nil {
			errs = append(errs, fmt.Errorf("sync device cordons on node %s: %w", nodeName, err))

			// A failed read leaves the device state unknown. A failed write still
			// gives ResourceInfo the cordons observed before the attempted change.
			if actualCordons == nil {
				continue
			}
		}

		observed[nodeName] = actualCordons
	}

	return observed, errors.Join(errs...)
}

func applyDeviceCordons(
	parent context.Context, cordonCtx *accelerator.DeviceCordonContext, provider accelerator.DeviceCordon,
	nodeName string, desiredDeviceIDs sets.Set[string],
) (sets.Set[string], error) {
	// A slow scheduler on one node must not consume the time available to other nodes.
	ctx, cancel := context.WithTimeout(parent, managerOperationTimeout)
	defer cancel()

	cordonedDeviceIDs, err := provider.DeviceCordonStatus(ctx, cordonCtx, nodeName)
	// An unmanaged node has nothing to restore, but cannot accept new restrictions.
	if len(desiredDeviceIDs) == 0 && errors.Is(err, accelerator.ErrDeviceCordonUnavailable) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	currentDeviceIDs := sets.New(cordonedDeviceIDs...)
	if desiredDeviceIDs.Equal(currentDeviceIDs) {
		return currentDeviceIDs, nil
	}

	updatedDeviceIDs, err := provider.SetDeviceCordons(ctx, cordonCtx, nodeName, sets.List(desiredDeviceIDs))
	if err != nil {
		// Never report a requested cordon or release that the scheduler did not confirm.
		return currentDeviceIDs, err
	}

	return sets.New(updatedDeviceIDs...), nil
}

// Cleanup must restore scheduling before the scheduler is removed. Discovery
// labels may already be gone, so let the plugin check which nodes it manages.
func (manager deviceManager) Cleanup(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	cordonCtx := &accelerator.DeviceCordonContext{Cluster: reconcileCtx.Cluster, Client: reconcileCtx.ctrClient}
	var errs []error

	for acceleratorType, plugin := range manager.plugins {
		// Disabling virtualization does not remove restrictions already held by the scheduler.
		if !plugin.compatibility.SupportsCluster(reconcileCtx.Cluster) {
			continue
		}

		for index := range nodes {
			nodeName := nodes[index].Name
			if _, err := applyDeviceCordons(reconcileCtx.Ctx, cordonCtx, plugin.cordon, nodeName, nil); err != nil {
				errs = append(errs, fmt.Errorf("clear %s device cordons on node %s: %w", acceleratorType, nodeName, err))
			}
		}
	}

	return errors.Join(errs...)
}
