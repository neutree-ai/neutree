package cluster

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type deviceManager struct {
	plugins []accelerator.Plugin
}

func newDeviceManager(provider accelerator.PluginProvider) deviceManager {
	manager := deviceManager{}
	if provider == nil {
		return manager
	}

	for _, name := range provider.SupportPlugins() {
		if plugin, ok := provider.GetPlugin(name); ok {
			manager.plugins = append(manager.plugins, plugin)
		}
	}

	return manager
}

type deviceStatus struct {
	inventoryUnavailable bool
	// Only IDs confirmed in this pass may receive a new scheduling flag.
	present  sets.Set[string]
	disabled sets.Set[string]
}

func (manager *deviceManager) match(node *corev1.Node) (accelerator.Plugin, error) {
	var matched accelerator.Plugin

	for _, plugin := range manager.plugins {
		matcher, ok := plugin.(accelerator.NodeMatcher)
		if !ok || !matcher.MatchNode(node.Labels) {
			continue
		}

		if matched != nil {
			return nil, fmt.Errorf("multiple accelerator plugins match node %s: %s and %s", node.Name, matched.Resource(), plugin.Resource())
		}

		matched = plugin
	}

	return matched, nil
}

// Sync uses only successfully collected inventories to select devices for new cordons.
func (manager *deviceManager) Sync(
	rc *ReconcileContext, nodes []corev1.Node, resources map[string]*v1.NodeResourceStatus,
) (map[string]deviceStatus, error) {
	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	targets := make(map[string][]string, len(rc.Cluster.Spec.Nodes))

	// A disabled cluster may retain policies for devices that disappeared before teardown.
	if rc.Cluster.Spec.AcceleratorVirtualizationEnabled() {
		for _, policy := range rc.Cluster.Spec.Nodes {
			targets[policy.Name] = policy.CordonDevices
		}
	}

	var errs []error

	// Profile agents must report matching hardware even if device scheduling is disabled.
	agent, err := clusterversion.SelectNodeAgent(rc.Cluster.GetVersion())
	if err != nil {
		errs = append(errs, fmt.Errorf("select Node Agent for device inventory: %w", err))
	}

	requireInventory := agent.Contract == clusterversion.NodeAgentContractProfile
	dc := &accelerator.DeviceCordonContext{Cluster: rc.Cluster, Client: rc.ctrClient}
	result := make(map[string]deviceStatus, len(nodes))

	for index := range nodes {
		node := &nodes[index]
		desired := targets[node.Name]
		plugin, matchErr := manager.match(node)

		var present sets.Set[string]
		var inventoryErr error

		if resources != nil {
			required := requireInventory && (plugin != nil || matchErr != nil)

			present, inventoryErr = currentDeviceIDs(node.Name, resources[node.Name], required)
			if inventoryErr != nil {
				errs = append(errs, inventoryErr)
			}
		}

		if matchErr != nil {
			errs = append(errs, matchErr)
		}

		// Restoring scheduling does not require a device inventory.
		unavailable := resources == nil || inventoryErr != nil
		if matchErr != nil || (unavailable && len(desired) > 0) {
			result[node.Name] = deviceStatus{inventoryUnavailable: unavailable}
			continue
		}

		status, err := manager.syncNode(ctx, dc, node.Name, plugin, present, desired)
		if err != nil {
			errs = append(errs, fmt.Errorf("sync device cordons on node %s: %w", node.Name, err))
		}

		status.inventoryUnavailable = unavailable || status.inventoryUnavailable
		result[node.Name] = status
	}

	return result, errors.Join(errs...)
}

// Only the current resource view can authorize device changes.
func currentDeviceIDs(nodeName string, resource *v1.NodeResourceStatus, required bool) (sets.Set[string], error) {
	if resource == nil {
		return nil, fmt.Errorf("node %s appeared after resource collection", nodeName)
	}

	present := sets.New[string]()

	for _, device := range resource.Devices {
		if device != nil {
			present.Insert(device.UUID)
		}
	}

	if required && len(present) == 0 {
		return nil, fmt.Errorf("waiting for Node Agent to report accelerator devices on node %s", nodeName)
	}

	return present, nil
}

func (manager *deviceManager) syncNode(
	ctx context.Context, dc *accelerator.DeviceCordonContext, nodeName string,
	plugin accelerator.Plugin, present sets.Set[string], desired []string,
) (deviceStatus, error) {
	// A node outside the plugin's supported scope has no device scheduling flag.
	status := deviceStatus{present: present}

	provider, implemented := plugin.(accelerator.DeviceCordon)
	if !implemented || !internalaccelerator.PluginCapabilities(plugin)[accelerator.FeatureDeviceCordon].Supports(dc.Cluster) {
		if len(desired) == 0 {
			if !dc.Cluster.Spec.AcceleratorVirtualizationEnabled() {
				return status, nil
			}

			return status, manager.clearNode(ctx, dc, nodeName)
		}

		if plugin == nil {
			return status, errors.New("no accelerator plugin matches this node")
		}

		return status, fmt.Errorf("accelerator %s does not support device cordons", plugin.Resource())
	}

	// Report the last confirmed state even when the requested update fails.
	disabled, err := provider.DeviceCordonStatus(ctx, dc, nodeName)
	if errors.Is(err, accelerator.ErrDeviceCordonUnavailable) {
		if len(desired) == 0 {
			return status, nil
		}

		return status, err
	}

	if err != nil {
		return deviceStatus{}, err
	}

	// The running version may still support cordons while the requested agent version changes.
	if len(desired) > 0 && len(present) == 0 {
		return deviceStatus{inventoryUnavailable: true}, fmt.Errorf("waiting for Node Agent to report accelerator devices on node %s", nodeName)
	}

	status.disabled = sets.New(disabled...)

	wanted := desiredDeviceCordons(dc.Cluster, nodeName, present, desired)
	if wanted.Equal(status.disabled) {
		return status, nil
	}

	updated, err := provider.SetDeviceCordons(ctx, dc, nodeName, sets.List(wanted))
	if err != nil {
		return status, err
	}

	status.disabled = sets.New(updated...)
	if !wanted.Equal(status.disabled) {
		return status, fmt.Errorf("expected disabled devices %v, observed %v", sets.List(wanted), sets.List(status.disabled))
	}

	return status, nil
}

func desiredDeviceCordons(cluster *v1.Cluster, name string, present sets.Set[string], desired []string) sets.Set[string] {
	wanted := sets.New(desired...)
	if wanted.Len() == 0 {
		return wanted
	}

	for _, id := range sets.List(wanted.Difference(present)) {
		klog.Warningf("Skipping missing device %s on node %s in cluster %s", id, name, cluster.Key())
	}

	return wanted.Intersection(present)
}

// Cleanup reads the live cordons before the virtualization component removes its labels.
func (manager *deviceManager) Cleanup(rc *ReconcileContext, nodes []corev1.Node) error {
	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	dc := &accelerator.DeviceCordonContext{Cluster: rc.Cluster, Client: rc.ctrClient}
	var errs []error

	for index := range nodes {
		node := &nodes[index]
		if err := manager.clearNode(ctx, dc, node.Name); err != nil {
			errs = append(errs, fmt.Errorf("clear device cordons on node %s: %w", node.Name, err))
		}
	}

	return errors.Join(errs...)
}

func (manager *deviceManager) clearNode(ctx context.Context, dc *accelerator.DeviceCordonContext, nodeName string) error {
	for _, plugin := range manager.plugins {
		provider, ok := plugin.(accelerator.DeviceCordon)
		if !ok {
			continue
		}

		disabled, err := provider.DeviceCordonStatus(ctx, dc, nodeName)
		if errors.Is(err, accelerator.ErrDeviceCordonUnavailable) {
			continue
		}

		if err != nil {
			return err
		}

		if len(disabled) == 0 {
			continue
		}

		remaining, err := provider.SetDeviceCordons(ctx, dc, nodeName, nil)
		if err != nil {
			return err
		}

		if len(remaining) != 0 {
			return fmt.Errorf("devices %v are still disabled", remaining)
		}
	}

	return nil
}
