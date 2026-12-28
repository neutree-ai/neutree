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

type deviceManager map[string]devicePlugin

func registeredDevicePlugins(provider accelerator.PluginProvider) deviceManager {
	plugins := make(deviceManager)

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

	return plugins
}

func (manager deviceManager) matchNodes(nodes []corev1.Node, nodeResources map[string]*v1.NodeResourceStatus) (map[string]string, error) {
	// A node may start advertising accelerators after we collected resources.
	// Check the latest labels before deciding which plugin should control its devices.
	nodeAccelerators := make(map[string]string)

	for acceleratorType, plugin := range manager {
		for index := range nodes {
			node := &nodes[index]
			if !plugin.matcher.MatchNode(node.Labels) {
				continue
			}

			if otherType, matched := nodeAccelerators[node.Name]; matched {
				return nil, fmt.Errorf("multiple accelerator plugins match node %s: %s and %s", node.Name, otherType, acceleratorType)
			}

			// Without device IDs, every configured device would appear to have been
			// removed. Applying that empty list would restore scheduling on all devices.
			nodeResource := nodeResources[node.Name]
			if nodeResource == nil || len(nodeResource.Devices) == 0 {
				return nil, fmt.Errorf("waiting for device inventory on node %s", node.Name)
			}

			nodeAccelerators[node.Name] = acceleratorType
		}
	}

	return nodeAccelerators, nil
}

// A missing node entry means no observation. A nil set means the plugin
// confirmed that it does not manage this node; an empty set allows all devices.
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

	ctx, cancel := context.WithTimeout(reconcileCtx.Ctx, managerOperationTimeout)
	defer cancel()

	cordonCtx := &accelerator.DeviceCordonContext{Cluster: reconcileCtx.Cluster, Client: reconcileCtx.ctrClient}
	observed := make(map[string]sets.Set[string], len(nodeAccelerators))
	var errs []error

	// After discovery resumes, reconcile the latest spec rather than replaying missed changes.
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

		blocked, err := applyDeviceCordons(ctx, cordonCtx, manager[acceleratorType].cordon, nodeName, desired)
		if err != nil {
			errs = append(errs, fmt.Errorf("sync device cordons on node %s: %w", nodeName, err))

			// A failed write still returns the state read before the attempt.
			if blocked == nil {
				continue
			}
		}

		observed[nodeName] = blocked
	}

	return observed, errors.Join(errs...)
}

// An empty target restores scheduling in both normal reconciliation and teardown.
func applyDeviceCordons(
	ctx context.Context, cordonCtx *accelerator.DeviceCordonContext, provider accelerator.DeviceCordon,
	nodeName string, desiredDeviceIDs sets.Set[string],
) (sets.Set[string], error) {
	cordonedDeviceIDs, err := provider.DeviceCordonStatus(ctx, cordonCtx, nodeName)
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
		return currentDeviceIDs, err
	}

	return sets.New(updatedDeviceIDs...), nil
}

// Cleanup reads the live cordons before the virtualization component removes its labels.
func (manager deviceManager) Cleanup(reconcileCtx *ReconcileContext, nodes []corev1.Node) error {
	ctx, cancel := context.WithTimeout(reconcileCtx.Ctx, managerOperationTimeout)
	defer cancel()

	cordonCtx := &accelerator.DeviceCordonContext{Cluster: reconcileCtx.Cluster, Client: reconcileCtx.ctrClient}
	var errs []error

	for acceleratorType, plugin := range manager {
		// The target spec may already have virtualization turned off.
		if !plugin.compatibility.SupportsCluster(reconcileCtx.Cluster) {
			continue
		}

		for index := range nodes {
			nodeName := nodes[index].Name
			if _, err := applyDeviceCordons(ctx, cordonCtx, plugin.cordon, nodeName, nil); err != nil {
				errs = append(errs, fmt.Errorf("clear %s device cordons on node %s: %w", acceleratorType, nodeName, err))
			}
		}
	}

	return errors.Join(errs...)
}
