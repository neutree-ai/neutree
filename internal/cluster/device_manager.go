package cluster

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/neutree-ai/neutree/api/v1"
	internalaccelerator "github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type deviceManager struct {
	plugins []accelerator.Plugin
}

func newDeviceManager(provider accelerator.PluginProvider) *deviceManager {
	manager := &deviceManager{}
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

func (manager *deviceManager) match(node *accelerator.DeviceCordonContext) (accelerator.Plugin, error) {
	var matched accelerator.Plugin

	for _, plugin := range manager.plugins {
		matcher, ok := plugin.(accelerator.NodeMatcher)
		if !ok || !matcher.MatchNode(node.Labels) {
			continue
		}

		if matched != nil {
			return nil, fmt.Errorf("multiple accelerator plugins match node %s: %s and %s", node.NodeName, matched.Resource(), plugin.Resource())
		}

		matched = plugin
	}

	return matched, nil
}

func deviceCordonProvider(plugin accelerator.Plugin, node *accelerator.DeviceCordonContext) accelerator.DeviceCordon {
	provider, ok := plugin.(accelerator.DeviceCordon)
	if !ok {
		return nil
	}

	if !node.Cleanup && !internalaccelerator.PluginCapabilities(plugin)[accelerator.FeatureDeviceCordon].Supports(node.Cluster) {
		return nil
	}

	return provider
}

func (manager *deviceManager) sync(ctx context.Context, node *accelerator.DeviceCordonContext, devices []*v1.DeviceResource, desired []string) error {
	plugin, err := manager.match(node)
	if err != nil {
		return err
	}

	if plugin == nil {
		if len(desired) == 0 {
			return manager.cleanup(ctx, node)
		}

		return fmt.Errorf("no accelerator plugin supports device cordons on node %s", node.NodeName)
	}

	provider := deviceCordonProvider(plugin, node)
	if provider == nil {
		if len(desired) == 0 {
			return nil
		}

		return fmt.Errorf("accelerator %s does not support device cordons on node %s", plugin.Resource(), node.NodeName)
	}

	status, err := provider.DeviceCordonStatus(node)
	if err != nil {
		return fmt.Errorf("read device cordons on node %s: %w", node.NodeName, err)
	}

	if !status.Managed {
		if len(desired) == 0 {
			return nil
		}

		return fmt.Errorf("node %s is outside the device cordon scope of %s", node.NodeName, plugin.Resource())
	}

	actual := sets.New(status.Disabled...)
	wanted := sets.New(desired...)

	defer func() {
		for _, device := range devices {
			if device != nil {
				usable := !actual.Has(device.UUID)
				device.Usable = &usable
			}
		}
	}()

	if len(desired) > 0 {
		missing := wanted.Clone()

		for _, device := range devices {
			if device != nil {
				missing.Delete(device.UUID)
			}
		}

		if missing.Len() > 0 {
			return fmt.Errorf("devices %v are missing on node %s", sets.List(missing), node.NodeName)
		}
	}

	if wanted.Equal(actual) {
		return nil
	}

	updated, err := updateDeviceCordons(ctx, provider, node, desired)
	if updated.Managed {
		actual = sets.New(updated.Disabled...)
	}

	return err
}

func (manager *deviceManager) cleanup(ctx context.Context, node *accelerator.DeviceCordonContext) error {
	var owner accelerator.DeviceCordon

	for _, plugin := range manager.plugins {
		provider := deviceCordonProvider(plugin, node)
		if provider == nil {
			continue
		}

		status, err := provider.DeviceCordonStatus(node)
		if err != nil {
			return fmt.Errorf("read device cordons on node %s: %w", node.NodeName, err)
		}

		if !status.Managed || len(status.Disabled) == 0 {
			continue
		}

		if owner != nil {
			return fmt.Errorf("multiple accelerator plugins manage device cordons on node %s", node.NodeName)
		}

		owner = provider
	}

	if owner == nil {
		return nil
	}

	_, err := updateDeviceCordons(ctx, owner, node, nil)

	return err
}

func updateDeviceCordons(
	ctx context.Context, provider accelerator.DeviceCordon, node *accelerator.DeviceCordonContext, desired []string,
) (accelerator.DeviceCordonStatus, error) {
	if err := provider.SetDeviceCordons(ctx, node, desired); err != nil {
		return accelerator.DeviceCordonStatus{}, fmt.Errorf("update device cordons on node %s: %w", node.NodeName, err)
	}

	updated, err := provider.DeviceCordonStatus(node)
	if err != nil {
		return accelerator.DeviceCordonStatus{}, fmt.Errorf("read updated device cordons on node %s: %w", node.NodeName, err)
	}

	if !updated.Managed || !sets.New(desired...).Equal(sets.New(updated.Disabled...)) {
		return updated, fmt.Errorf("device cordons on node %s do not match the requested devices after update", node.NodeName)
	}

	return updated, nil
}
