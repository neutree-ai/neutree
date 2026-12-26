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

type deviceManager struct {
	plugins []accelerator.DeviceCordon
}

func newDeviceManager(provider accelerator.PluginProvider) deviceManager {
	manager := deviceManager{}

	for _, name := range provider.SupportPlugins() {
		registered, _ := provider.GetPlugin(name)
		if plugin, ok := registered.(accelerator.DeviceCordon); ok {
			manager.plugins = append(manager.plugins, plugin)
		}
	}

	return manager
}

func (manager *deviceManager) requiresInventory(cluster *v1.Cluster, labels map[string]string) bool {
	for _, plugin := range manager.plugins {
		if plugin.MatchNode(labels) && plugin.Capabilities()[accelerator.FeatureDeviceCordon].Supports(cluster) {
			return true
		}
	}

	return false
}

func (manager *deviceManager) Sync(
	rc *ReconcileContext, nodes []corev1.Node, resources map[string]*v1.NodeResourceStatus,
) (map[string]sets.Set[string], error) {
	result := make(map[string]sets.Set[string])

	// Resolve ambiguous matches before writing any device policy.
	matches := make(map[string]accelerator.DeviceCordon)

	for _, provider := range manager.plugins {
		if !provider.Capabilities()[accelerator.FeatureDeviceCordon].Supports(rc.Cluster) {
			continue
		}

		for index := range nodes {
			node := &nodes[index]
			if !provider.MatchNode(node.Labels) {
				continue
			}

			if other, matched := matches[node.Name]; matched {
				return nil, fmt.Errorf("multiple accelerator plugins match node %s: %s and %s", node.Name, other.Resource(), provider.Resource())
			}

			resource := resources[node.Name]
			if resource == nil || len(resource.Devices) == 0 {
				return nil, fmt.Errorf("waiting for Node Agent to report accelerator devices on node %s", node.Name)
			}

			matches[node.Name] = provider
		}
	}

	targets := make(map[string][]string, len(rc.Cluster.Spec.Nodes))
	for _, policy := range rc.Cluster.Spec.Nodes {
		targets[policy.Name] = policy.CordonDevices
	}

	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	dc := &accelerator.DeviceCordonContext{Cluster: rc.Cluster, Client: rc.ctrClient}
	var errs []error

	for name, provider := range matches {
		wanted := desiredDeviceCordons(rc.Cluster, name, resources[name].Devices, targets[name])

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
	ctx, cancel := context.WithTimeout(rc.Ctx, schedulingTimeout)
	defer cancel()

	dc := &accelerator.DeviceCordonContext{Cluster: rc.Cluster, Client: rc.ctrClient}
	var errs []error

	for _, provider := range manager.plugins {
		// The target spec may already have virtualization turned off.
		if !provider.Capabilities()[accelerator.FeatureDeviceCordon].SupportsCluster(rc.Cluster) {
			continue
		}

		for index := range nodes {
			name := nodes[index].Name
			if _, err := applyDeviceCordons(ctx, dc, provider, name, nil); err != nil {
				errs = append(errs, fmt.Errorf("clear %s device cordons on node %s: %w", provider.Resource(), name, err))
			}
		}
	}

	return errors.Join(errs...)
}
