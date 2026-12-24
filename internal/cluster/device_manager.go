package cluster

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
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

func (manager *deviceManager) inventoryNodes(nodes []corev1.Node) sets.Set[string] {
	expected := sets.New[string]()

	for _, plugin := range manager.plugins {
		matcher, ok := plugin.(accelerator.NodeMatcher)
		if !ok {
			continue
		}

		for index := range nodes {
			node := &nodes[index]
			if matcher.MatchNode(node.Labels) {
				expected.Insert(node.Name)
			}
		}
	}

	return expected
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

func (manager *deviceManager) Sync(rc *ReconcileContext, nodes []corev1.Node, unavailable sets.Set[string]) error {
	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	targets := make(map[string][]string, len(rc.Cluster.Spec.Nodes))
	for _, policy := range rc.Cluster.Spec.Nodes {
		targets[policy.Name] = policy.CordonDevices
	}

	dc := &accelerator.DeviceCordonContext{Cluster: rc.Cluster}
	var errs []error

	for index := range nodes {
		node := &nodes[index]
		desired := targets[node.Name]

		if unavailable.Has(node.Name) && len(desired) > 0 {
			continue
		}

		var devices []*v1.DeviceResource
		if info := rc.Cluster.Status.ResourceInfo; info != nil && info.NodeResources[node.Name] != nil {
			devices = info.NodeResources[node.Name].Devices
		}

		if err := manager.syncNode(ctx, dc, rc.ctrClient, node, devices, desired); err != nil {
			errs = append(errs, fmt.Errorf("sync device cordons on node %s: %w", node.Name, err))
		}
	}

	return errors.Join(errs...)
}

func (manager *deviceManager) syncNode(
	ctx context.Context, dc *accelerator.DeviceCordonContext, writer client.Client, node *corev1.Node, devices []*v1.DeviceResource, desired []string,
) error {
	plugin, err := manager.match(node)
	if err != nil {
		return err
	}

	provider, implemented := plugin.(accelerator.DeviceCordon)
	if !implemented || !internalaccelerator.PluginCapabilities(plugin)[accelerator.FeatureDeviceCordon].Supports(dc.Cluster) {
		setDeviceUsability(devices, nil)

		if len(desired) == 0 {
			if !dc.Cluster.Spec.AcceleratorVirtualizationEnabled() {
				return nil
			}

			return manager.clearNode(ctx, dc, writer, node)
		}

		if plugin == nil {
			return errors.New("no accelerator plugin matches this node")
		}

		return fmt.Errorf("accelerator %s does not support device cordons", plugin.Resource())
	}

	disabled, err := provider.DeviceCordonStatus(dc, node.Name, node.Labels, node.Annotations)
	if errors.Is(err, accelerator.ErrDeviceCordonUnavailable) {
		setDeviceUsability(devices, nil)

		if len(desired) == 0 {
			return nil
		}
	}

	if err != nil {
		return err
	}

	if len(desired) > 0 && len(devices) == 0 {
		return fmt.Errorf("waiting for Node Agent to report accelerator devices on node %s", node.Name)
	}

	wanted := desiredDeviceCordons(dc.Cluster, node.Name, devices, desired)
	actual := sets.New(disabled...)

	if wanted.Equal(actual) {
		setDeviceUsability(devices, actual)
		return nil
	}

	updated, err := provider.SetDeviceCordons(ctx, dc, node.Name, sets.List(wanted), writer)
	if err != nil {
		setDeviceUsability(devices, actual)
		return err
	}

	actual = sets.New(updated...)
	setDeviceUsability(devices, actual)

	if !wanted.Equal(actual) {
		return fmt.Errorf("expected disabled devices %v, observed %v", sets.List(wanted), sets.List(actual))
	}

	return nil
}

func desiredDeviceCordons(cluster *v1.Cluster, name string, devices []*v1.DeviceResource, desired []string) sets.Set[string] {
	wanted := sets.New(desired...)
	if wanted.Len() == 0 {
		return wanted
	}

	present := sets.New[string]()

	for _, device := range devices {
		if device != nil {
			present.Insert(device.UUID)
		}
	}

	for _, id := range sets.List(wanted.Difference(present)) {
		klog.Warningf("Skipping missing device %s on node %s in cluster %s", id, name, cluster.Key())
	}

	return wanted.Intersection(present)
}

func setDeviceUsability(devices []*v1.DeviceResource, disabled sets.Set[string]) {
	for _, device := range devices {
		if device == nil {
			continue
		}

		if disabled == nil {
			device.Usable = nil
		} else {
			device.Usable = ptr.To(!disabled.Has(device.UUID))
		}
	}
}

func (manager *deviceManager) Cleanup(rc *ReconcileContext, nodes []corev1.Node) error {
	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	dc := &accelerator.DeviceCordonContext{Cluster: rc.Cluster}
	var errs []error

	for index := range nodes {
		node := &nodes[index]
		if err := manager.clearNode(ctx, dc, rc.ctrClient, node); err != nil {
			errs = append(errs, fmt.Errorf("clear device cordons on node %s: %w", node.Name, err))
		}
	}

	return errors.Join(errs...)
}

func (manager *deviceManager) clearNode(ctx context.Context, dc *accelerator.DeviceCordonContext, writer client.Client, node *corev1.Node) error {
	for _, plugin := range manager.plugins {
		provider, ok := plugin.(accelerator.DeviceCordon)
		if !ok {
			continue
		}

		disabled, err := provider.DeviceCordonStatus(dc, node.Name, node.Labels, node.Annotations)
		if errors.Is(err, accelerator.ErrDeviceCordonUnavailable) {
			continue
		}

		if err != nil {
			return err
		}

		if len(disabled) == 0 {
			continue
		}

		remaining, err := provider.SetDeviceCordons(ctx, dc, node.Name, nil, writer)
		if err != nil {
			return err
		}

		if len(remaining) != 0 {
			return fmt.Errorf("devices %v are still disabled", remaining)
		}
	}

	return nil
}
