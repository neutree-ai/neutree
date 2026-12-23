package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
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

	nodes := &corev1.NodeList{}
	if err := rc.ctrClient.List(ctx, nodes); err != nil {
		return fmt.Errorf("list device scheduling nodes: %w", err)
	}

	var errs []error
	configured := make(map[string][]string)
	owner := -1

	for index := range nodes.Items {
		node := &nodes.Items[index]
		for providerIndex, provider := range manager.providers {
			ids, managed := provider.ConfiguredDeviceCordons(node.Labels, node.Annotations)
			if !managed {
				continue
			}

			if owner >= 0 && providerIndex != owner {
				return errors.New("multiple accelerator plugins manage device scheduling")
			}

			owner = providerIndex
			configured[node.Name] = ids
		}
	}

	for name, policy := range targets {
		if _, found := configured[name]; len(policy.CordonDevices) > 0 && !found {
			errs = append(errs, fmt.Errorf("no device scheduling provider for node %s", name))
		}
	}

	if owner < 0 {
		return errors.Join(errs...)
	}

	var snapshot map[string]accelerator.NodeDeviceStatus

	provider := manager.providers[owner]

	if !cleanup {
		var err error

		snapshot, err = provider.DeviceStatus(ctx, rc.Cluster)
		if err != nil {
			errs = append(errs, err)
		}
	}

	for index := range nodes.Items {
		node := &nodes.Items[index]
		ids, managed := configured[node.Name]

		if !managed {
			continue
		}

		cached := snapshot[node.Name]
		if cached.UID != "" && cached.UID == string(node.UID) {
			manager.observed[node.Name] = cached
		}

		if err := manager.apply(ctx, rc.Cluster, provider, node.Name, ids, targets[node.Name].CordonDevices, cleanup); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (manager *deviceManager) apply(ctx context.Context, cluster *v1.Cluster, provider accelerator.DeviceCordon,
	name string, configured, desired []string, cleanup bool,
) error {
	cached, registered := manager.observed[name]
	want := sets.New(desired...)

	if len(desired) > 0 {
		if !registered {
			return fmt.Errorf("node %s is not registered with the device scheduler", name)
		}

		if missing := want.Difference(sets.New(cached.Devices...)); missing.Len() > 0 {
			return fmt.Errorf("devices %v are missing on node %s", sets.List(missing), name)
		}
	}

	changed := !want.Equal(sets.New(configured...))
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
