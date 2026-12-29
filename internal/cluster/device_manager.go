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
	// Two plugins matching the same node could overwrite each other's restrictions.
	// Reject ambiguous ownership before either plugin writes a cordon.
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
	// Clear restrictions left on nodes so they do not take effect again when HAMi is reinstalled.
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

	// Removing the last GPU cordon can remove the node from the spec entirely.
	// Visit every matching node so the scheduler also releases those GPUs.
	for index := range nodes {
		node := &nodes[index]
		nodeName := node.Name

		acceleratorType, matched := nodeAccelerators[nodeName]
		if !matched {
			if len(cordonDevicesByNode[nodeName]) > 0 {
				klog.Warningf("Leaving device cordons unchanged on node %s in cluster %s: no accelerator plugin matches the node", nodeName, reconcileCtx.Cluster.Key())
			}

			continue
		}

		// Releasing all GPUs needs no inventory. Only a non-empty policy needs
		// the Node Agent to confirm which requested GPUs are still present.
		var desired sets.Set[string]

		if ids := cordonDevicesByNode[nodeName]; len(ids) > 0 {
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

			configured := sets.New(ids...)
			for _, id := range sets.List(configured.Difference(present)) {
				klog.Warningf("Skipping missing device %s on node %s in cluster %s", id, nodeName, reconcileCtx.Cluster.Key())
			}

			desired = configured.Intersection(present)
		}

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

// The Node Agent may already be gone during teardown. Releasing all GPUs needs no inventory.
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
