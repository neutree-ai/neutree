package plugin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator/resourceparser"
	"github.com/neutree-ai/neutree/internal/util"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

var _ accelerator.DeviceCordon = (*GPUAcceleratorPlugin)(nil)

// HAMi is the current NVIDIA backend. Other device schedulers may use a different protocol.
const deviceCordonAnnotation = "hami.io/device-cordon"

func (*GPUAcceleratorPlugin) Capabilities() accelerator.Capabilities {
	return accelerator.Capabilities{
		accelerator.FeatureDeviceCordon: {
			ClusterTypes:           []string{v1.KubernetesClusterType},
			ClusterVersion:         ">1.3.0",
			RequiresVirtualization: true,
		},
	}
}

func splitDeviceIDs(value string) []string {
	var ids []string

	for id := range strings.SplitSeq(value, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}

	return ids
}

func (*GPUAcceleratorPlugin) SetDeviceCordons(ctx context.Context, cluster *v1.Cluster, nodeName string, deviceIDs []string) error {
	writer, err := util.GetClientFromCluster(cluster)
	if err != nil {
		return fmt.Errorf("create device client for %s: %w", nodeName, err)
	}

	node := &corev1.Node{}
	if err := writer.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return fmt.Errorf("get node %s for device scheduling: %w", nodeName, err)
	}

	if node.Labels[NvidiaGPUVirtualizationLabelKey] != "true" {
		return fmt.Errorf("node %s is outside device scheduling scope", nodeName)
	}

	if len(deviceIDs) > 0 && node.Labels[NvidiaGPUDiscoveryLabelKey] != NvidiaGPUDiscoveryLabelValue {
		return fmt.Errorf("node %s no longer reports NVIDIA devices", nodeName)
	}

	ids := slices.Clone(deviceIDs)
	slices.Sort(ids)
	desired := strings.Join(ids, ",")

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
		return fmt.Errorf("set device cordons on %s: %w", nodeName, err)
	}

	return nil
}

func (*GPUAcceleratorPlugin) DeviceStatus(ctx context.Context, cluster *v1.Cluster) (map[string]accelerator.NodeDeviceStatus, error) {
	clientset, err := util.GetClientSetFromCluster(cluster)
	if err != nil {
		return nil, err
	}

	managed, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: NvidiaGPUVirtualizationLabelKey + "=true"})
	if err != nil {
		return nil, fmt.Errorf("list NVIDIA scheduling nodes: %w", err)
	}

	result := make(map[string]accelerator.NodeDeviceStatus, len(managed.Items))
	cleanup := !cluster.Spec.AcceleratorVirtualizationEnabled() ||
		(cluster.Metadata != nil && cluster.Metadata.DeletionTimestamp != "")
	var errs []error

	for index := range managed.Items {
		node := &managed.Items[index]
		status := accelerator.NodeDeviceStatus{Disabled: splitDeviceIDs(node.Annotations[deviceCordonAnnotation])}

		if !cleanup && node.Labels[NvidiaGPUDiscoveryLabelKey] == NvidiaGPUDiscoveryLabelValue {
			devices, parseErr := resourceparser.ParseDeviceAnnotations(node.Annotations)
			if parseErr != nil {
				errs = append(errs, fmt.Errorf("read devices on %s: %w", node.Name, parseErr))
			}

			for _, device := range devices {
				status.Devices = append(status.Devices, device.UUID)
			}
		}

		result[node.Name] = status
	}

	return result, errors.Join(errs...)
}
