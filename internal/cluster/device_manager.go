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
	confirmed map[string]bool
	pending   bool
}

func newDeviceManager(plugins accelerator.PluginProvider) *deviceManager {
	manager := &deviceManager{
		observed:  make(map[string]accelerator.NodeDeviceStatus),
		confirmed: make(map[string]bool),
	}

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

func (manager *deviceManager) sync(rc *ReconcileContext, targets map[string]v1.ClusterNodeSpec, cleanup bool) error {
	ctx, cancel := context.WithTimeout(rc.Ctx, 30*time.Second)
	defer cancel()

	var errs []error
	var owner accelerator.DeviceCordon

	for _, provider := range manager.providers {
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

	for name, policy := range targets {
		if _, found := manager.observed[name]; len(policy.CordonDevices) > 0 && !found {
			errs = append(errs, fmt.Errorf("no device scheduling provider for node %s", name))
		}
	}

	for name := range manager.observed {
		if err := manager.apply(ctx, rc.Cluster, owner, name, targets[name].CordonDevices, cleanup); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (manager *deviceManager) apply(ctx context.Context, cluster *v1.Cluster, provider accelerator.DeviceCordon,
	name string, desired []string, cleanup bool,
) error {
	cached := manager.observed[name]
	registered := len(cached.Devices) > 0
	want := sets.New(desired...)

	if len(desired) > 0 {
		if !registered {
			return fmt.Errorf("node %s is not registered with the device scheduler", name)
		}

		if missing := want.Difference(sets.New(cached.Devices...)); missing.Len() > 0 {
			return fmt.Errorf("devices %v are missing on node %s", sets.List(missing), name)
		}
	}

	changed := !want.Equal(sets.New(cached.Configured...))
	if changed {
		if err := provider.SetDeviceCordons(ctx, cluster, name, desired); err != nil {
			return err
		}
	}

	if !cleanup && (changed || !registered || !want.Equal(sets.New(cached.Disabled...))) {
		manager.pending = true
		return nil
	}

	manager.confirmed[name] = registered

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
