package hami

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
	clusterversion "github.com/neutree-ai/neutree/internal/cluster/version"
	"github.com/neutree-ai/neutree/internal/util"
)

const deviceCordonAnnotation = "hami.io/device-cordon"

type schedulerNode struct {
	UID     string   `json:"uid"`
	Devices []string `json:"devices"`
	Cordon  string   `json:"cordon"`
}

func readDeviceCordons(ctx context.Context, cluster *v1.Cluster) (map[string]schedulerNode, error) {
	clientset, err := util.GetClientSetFromCluster(cluster)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	data, err := clientset.CoreV1().Services(util.ClusterNamespace(cluster)).
		ProxyGet("https", SchedulerName, "http", "device-cordons", nil).DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("read HAMi scheduler device cache: %w", err)
	}

	var nodes map[string]schedulerNode
	if err := json.Unmarshal(data, &nodes); err != nil {
		return nil, fmt.Errorf("decode HAMi scheduler device cache: %w", err)
	}

	return nodes, nil
}

func setDeviceCordon(ctx context.Context, writer client.Client, node *corev1.Node, devices []string) error {
	sorted := slices.Clone(devices)
	slices.Sort(sorted)
	desired := strings.Join(sorted, ",")

	if node.Annotations[deviceCordonAnnotation] == desired {
		return nil
	}

	before := node.DeepCopy()

	if desired == "" {
		delete(node.Annotations, deviceCordonAnnotation)
	} else {
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}

		node.Annotations[deviceCordonAnnotation] = desired
	}

	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := writer.Patch(ctx, node, patch); err != nil {
		return fmt.Errorf("apply GPU cordon on %s: %w", node.Name, err)
	}

	return nil
}

func reconcileNodeCordon(ctx context.Context, writer client.Client, node *corev1.Node,
	desired []string, cached schedulerNode, resources *v1.NodeResourceStatus,
) error {
	enabled := node.Labels[plugin.NvidiaGPUVirtualizationLabelKey] == "true"
	registered := enabled && node.Labels[plugin.NvidiaGPUDiscoveryLabelKey] == plugin.NvidiaGPUDiscoveryLabelValue &&
		cached.UID != "" && cached.UID == string(node.UID)

	if registered {
		projectDeviceCordons(resources, cached)
	}

	if len(desired) == 0 {
		if !enabled || node.Annotations[deviceCordonAnnotation] == "" {
			return nil
		}

		return setDeviceCordon(ctx, writer, node, nil)
	}

	if !registered {
		return fmt.Errorf("node %s is not registered with the HAMi scheduler", node.Name)
	}

	var errs []error
	devices := sets.New(cached.Devices...)
	applied := sets.New(strings.Split(node.Annotations[deviceCordonAnnotation], ",")...)
	valid := make([]string, 0, len(desired))

	for _, uuid := range desired {
		if devices.Has(uuid) || applied.Has(uuid) {
			valid = append(valid, uuid)
		} else {
			errs = append(errs, fmt.Errorf("device %s is not registered on node %s", uuid, node.Name))
		}
	}

	return errors.Join(errors.Join(errs...), setDeviceCordon(ctx, writer, node, valid))
}

func projectDeviceCordons(resources *v1.NodeResourceStatus, cached schedulerNode) {
	if resources == nil {
		return
	}

	registered := sets.New(cached.Devices...)
	disabled := sets.New[string]()

	for _, uuid := range strings.Split(cached.Cordon, ",") {
		disabled.Insert(strings.TrimSpace(uuid))
	}

	for _, card := range resources.Devices {
		if card != nil && registered.Has(card.UUID) {
			usable := !disabled.Has(card.UUID)
			card.Usable = &usable
		}
	}
}

func syncDeviceCordons(ctx context.Context, cluster *v1.Cluster, writer client.Client, cache map[string]schedulerNode,
	resources *v1.ClusterResources, cleanup bool,
) error {
	desired := make(map[string][]string)

	if !cleanup && cluster.Spec.Nodes != nil {
		for _, item := range *cluster.Spec.Nodes {
			if len(item.CordonDevices) > 0 {
				desired[item.Name] = item.CordonDevices
			}
		}
	}

	nodes := &corev1.NodeList{}
	if err := writer.List(ctx, nodes); err != nil {
		return fmt.Errorf("list nodes for GPU cordon: %w", err)
	}

	var errs []error

	for index := range nodes.Items {
		node := &nodes.Items[index]
		var status *v1.NodeResourceStatus

		if resources != nil {
			status = resources.NodeResources[node.Name]
		}

		err := reconcileNodeCordon(ctx, writer, node, desired[node.Name], cache[node.Name], status)
		if err != nil {
			errs = append(errs, err)
		}

		delete(desired, node.Name)
	}

	for name := range desired {
		errs = append(errs, fmt.Errorf("GPU cordon target node %s is missing", name))
	}

	return errors.Join(errs...)
}

func ReconcileDeviceCordons(ctx context.Context, cluster *v1.Cluster, writer client.Client, resources *v1.ClusterResources) error {
	if !cluster.Spec.AcceleratorVirtualizationEnabled() || cluster.Status == nil ||
		!clusterversion.SupportsCordon(cluster.Status.Version) {
		return nil
	}

	cache, err := readDeviceCordons(ctx, cluster)

	return errors.Join(err, syncDeviceCordons(ctx, cluster, writer, cache, resources, false))
}

func ClearDeviceCordons(ctx context.Context, cluster *v1.Cluster, writer client.Client) error {
	if !clusterversion.SupportsCordon(cluster.GetVersion()) {
		return nil
	}

	return syncDeviceCordons(ctx, cluster, writer, nil, nil, true)
}
