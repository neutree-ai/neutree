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
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type deviceManager struct {
	plugins []accelerator.Plugin
}

func newDeviceManager(provider accelerator.PluginProvider) deviceManager {
	manager := deviceManager{}

	for _, name := range provider.SupportPlugins() {
		if plugin, ok := provider.GetPlugin(name); ok {
			manager.plugins = append(manager.plugins, plugin)
		}
	}

	return manager
}

// Resolve the eligible plugins once per cluster, before inspecting individual nodes.
func (manager *deviceManager) cordonProviders(cluster *v1.Cluster, cleanup bool) map[string]accelerator.DeviceCordon {
	providers := make(map[string]accelerator.DeviceCordon)

	for _, plugin := range manager.plugins {
		provider, ok := plugin.(accelerator.DeviceCordon)
		if !ok {
			continue
		}

		rule := internalaccelerator.PluginCapabilities(plugin)[accelerator.FeatureDeviceCordon]
		if cleanup {
			// The desired spec already has virtualization disabled during teardown.
			rule.RequiresVirtualization = false
		}

		if rule.Supports(cluster) {
			providers[plugin.Resource()] = provider
		}
	}

	return providers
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

// Sync returns nil only when inventory collection fails before any scheduling writes.
func (manager *deviceManager) Sync(
	rc *ReconcileContext, nodes []corev1.Node, resources map[string]*v1.NodeResourceStatus,
) (map[string]sets.Set[string], error) {
	result := make(map[string]sets.Set[string])

	providers := manager.cordonProviders(rc.Cluster, false)
	if len(providers) == 0 {
		return result, nil
	}

	// Resolve every node before applying either policy.
	matches := make(map[string]accelerator.Plugin, len(nodes))

	for index := range nodes {
		node := &nodes[index]

		plugin, err := manager.match(node)
		if err != nil {
			return nil, err
		}

		resource := resources[node.Name]
		if plugin != nil && providers[plugin.Resource()] != nil && (resource == nil || len(resource.Devices) == 0) {
			return nil, fmt.Errorf("waiting for Node Agent to report accelerator devices on node %s", node.Name)
		}

		matches[node.Name] = plugin
	}

	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	targets := make(map[string][]string, len(rc.Cluster.Spec.Nodes))
	for _, policy := range rc.Cluster.Spec.Nodes {
		targets[policy.Name] = policy.CordonDevices
	}

	var errs []error

	dc := &accelerator.DeviceCordonContext{Cluster: rc.Cluster, Client: rc.ctrClient}

	for name, plugin := range matches {
		desired := targets[name]
		resource := resources[name]

		if plugin == nil {
			if len(desired) > 0 {
				errs = append(errs, fmt.Errorf("no accelerator plugin matches node %s", name))
			} else if (resource != nil && len(resource.Devices) > 0) || previouslyCordoned(rc.Cluster, name) {
				// Discovery can disappear before the existing policy is cleared.
				if err := clearNodeCordons(ctx, dc, name, providers); err != nil {
					errs = append(errs, err)
				}
			}

			continue
		}

		provider := providers[plugin.Resource()]
		if provider == nil {
			if len(desired) > 0 {
				errs = append(errs, fmt.Errorf("accelerator %s on node %s does not support device cordons", plugin.Resource(), name))
			}

			continue
		}

		wanted := desiredDeviceCordons(rc.Cluster, name, resource.Devices, desired)

		disabled, err := applyDeviceCordons(ctx, dc, provider, name, wanted)
		if err != nil {
			errs = append(errs, fmt.Errorf("sync device cordons on node %s: %w", name, err))
		}

		result[name] = disabled
	}

	return result, errors.Join(errs...)
}

// An empty target restores scheduling in both normal reconciliation and teardown.
func applyDeviceCordons(
	ctx context.Context, dc *accelerator.DeviceCordonContext, provider accelerator.DeviceCordon, nodeName string, wanted sets.Set[string],
) (sets.Set[string], error) {
	disabled, err := provider.DeviceCordonStatus(ctx, dc, nodeName)
	if len(wanted) == 0 && errors.Is(err, accelerator.ErrDeviceCordonUnavailable) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	actual := sets.New(disabled...)
	if wanted.Equal(actual) {
		return actual, nil
	}

	updated, err := provider.SetDeviceCordons(ctx, dc, nodeName, sets.List(wanted))
	if err != nil {
		return actual, err
	}

	return sets.New(updated...), nil
}

func previouslyCordoned(cluster *v1.Cluster, nodeName string) bool {
	if cluster.Status.ResourceInfo == nil {
		return false
	}

	node := cluster.Status.ResourceInfo.NodeResources[nodeName]
	if node == nil {
		return false
	}

	for _, device := range node.Devices {
		if device.Usable != nil && !*device.Usable {
			return true
		}
	}

	return false
}

func desiredDeviceCordons(cluster *v1.Cluster, name string, devices []*v1.DeviceResource, desired []string) sets.Set[string] {
	present := sets.New[string]()
	for _, device := range devices {
		present.Insert(device.UUID)
	}

	wanted := sets.New(desired...)
	for _, id := range sets.List(wanted.Difference(present)) {
		klog.Warningf("Skipping missing device %s on node %s in cluster %s", id, name, cluster.Key())
	}

	return wanted.Intersection(present)
}

// Cleanup reads the live cordons before the virtualization component removes its labels.
func (manager *deviceManager) Cleanup(rc *ReconcileContext, nodes []corev1.Node) error {
	providers := manager.cordonProviders(rc.Cluster, true)
	if len(providers) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	dc := &accelerator.DeviceCordonContext{Cluster: rc.Cluster, Client: rc.ctrClient}
	var errs []error

	for index := range nodes {
		node := &nodes[index]
		if err := clearNodeCordons(ctx, dc, node.Name, providers); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func clearNodeCordons(ctx context.Context, dc *accelerator.DeviceCordonContext, nodeName string, providers map[string]accelerator.DeviceCordon) error {
	var errs []error

	for name, provider := range providers {
		if _, err := applyDeviceCordons(ctx, dc, provider, nodeName, nil); err != nil {
			errs = append(errs, fmt.Errorf("clear %s device cordons on node %s: %w", name, nodeName, err))
		}
	}

	return errors.Join(errs...)
}
