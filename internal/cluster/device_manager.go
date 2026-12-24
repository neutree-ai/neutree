package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

type deviceManager struct {
	providers []accelerator.DeviceCordon
	observed  map[string]accelerator.NodeDeviceStatus
	pending   bool
}

func newDeviceManager(plugins accelerator.PluginProvider) *deviceManager {
	manager := &deviceManager{}

	if plugins != nil {
		for _, key := range plugins.SupportPlugins() {
			plugin, ok := plugins.GetPlugin(key)
			if !ok {
				continue
			}

			if provider, ok := plugin.(accelerator.DeviceCordon); ok {
				manager.providers = append(manager.providers, provider)
			}
		}
	}

	return manager
}

func (manager *deviceManager) sync(rc *ReconcileContext, targets map[string][]string) error {
	ctx, cancel := context.WithTimeout(rc.Ctx, 30*time.Second)
	defer cancel()

	manager.observed = nil
	manager.pending = false
	cleanup := targets == nil

	var errs []error
	var owner accelerator.DeviceCordon

	for _, provider := range manager.providers {
		if !cleanup {
			capabilities, ok := provider.(accelerator.CapabilityProvider)
			if !ok || !capabilities.Capabilities()[accelerator.FeatureDeviceCordon].Supports(rc.Cluster) {
				continue
			}
		}

		status, err := provider.DeviceStatus(ctx, rc.Cluster)
		if err != nil {
			if status == nil {
				return fmt.Errorf("discover device scheduling nodes: %w", err)
			}

			errs = append(errs, err)
		}

		if len(status) == 0 {
			continue
		}

		if owner != nil {
			return errors.New("multiple accelerator plugins manage device scheduling")
		}

		owner = provider
		manager.observed = status
	}

	for name := range targets {
		if _, found := manager.observed[name]; !found {
			errs = append(errs, fmt.Errorf("no device scheduling provider for node %s", name))
		}
	}

	for name := range manager.observed {
		if err := manager.apply(ctx, rc.Cluster, owner, name, targets[name], cleanup); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (manager *deviceManager) apply(ctx context.Context, cluster *v1.Cluster, provider accelerator.DeviceCordon,
	name string, desired []string, cleanup bool,
) error {
	status := manager.observed[name]
	want := sets.New(desired...)

	if missing := want.Difference(sets.New(status.Devices...)); missing.Len() > 0 {
		return fmt.Errorf("devices %v are missing on node %s", sets.List(missing), name)
	}

	if want.Equal(sets.New(status.Disabled...)) {
		return nil
	}

	if err := provider.SetDeviceCordons(ctx, cluster, name, desired); err != nil {
		return err
	}

	manager.pending = !cleanup

	return nil
}

func (manager *deviceManager) project(resources *v1.ClusterResources) {
	for name, node := range resources.NodeResources {
		if node == nil {
			continue
		}

		status := manager.observed[name]
		registered := sets.New(status.Devices...)
		disabled := sets.New(status.Disabled...)

		for _, card := range node.Devices {
			if card != nil && registered.Has(card.UUID) {
				usable := !disabled.Has(card.UUID)
				card.Usable = &usable
			}
		}
	}
}
