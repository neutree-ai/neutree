package plugin

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

var _ accelerator.DeviceCordon = (*GPUAcceleratorPlugin)(nil)

// HAMi is the current NVIDIA backend. Other device schedulers may use a different protocol.
const deviceCordonAnnotation = "hami.io/device-cordon"

func (*GPUAcceleratorPlugin) Capabilities() accelerator.Capabilities {
	return accelerator.Capabilities{
		accelerator.FeatureDeviceCordon: {
			ClusterTypes:           []string{v1.KubernetesClusterType},
			ClusterVersion:         accelerator.CordonClusterVersion,
			RequiresVirtualization: true,
		},
	}
}

func (*GPUAcceleratorPlugin) MatchNode(labels map[string]string) bool {
	return labels[NvidiaGPUDiscoveryLabelKey] == NvidiaGPUDiscoveryLabelValue
}

func (*GPUAcceleratorPlugin) DeviceCordonStatus(node *accelerator.DeviceCordonContext) (accelerator.DeviceCordonStatus, error) {
	if node.Labels[NvidiaGPUVirtualizationLabelKey] != "true" {
		return accelerator.DeviceCordonStatus{}, nil
	}

	status := accelerator.DeviceCordonStatus{Managed: true}

	for id := range strings.SplitSeq(node.Annotations[deviceCordonAnnotation], ",") {
		if id = strings.TrimSpace(id); id != "" {
			status.Disabled = append(status.Disabled, id)
		}
	}

	return status, nil
}

func (plugin *GPUAcceleratorPlugin) SetDeviceCordons(ctx context.Context, target *accelerator.DeviceCordonContext, deviceIDs []string) error {
	nodeName := target.NodeName
	node := &corev1.Node{}

	if err := target.Client.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return fmt.Errorf("get node %s for device scheduling: %w", nodeName, err)
	}

	// Only HAMi-managed nodes accept device cordons. Recheck scope because it may have changed since discovery.
	if node.Labels[NvidiaGPUVirtualizationLabelKey] != "true" || (len(deviceIDs) > 0 && !plugin.MatchNode(node.Labels)) {
		return fmt.Errorf("node %s is outside device scheduling scope", nodeName)
	}

	ids := slices.Clone(deviceIDs)
	slices.Sort(ids)
	desired := strings.Join(ids, ",")

	if node.Annotations[deviceCordonAnnotation] != desired {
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
		if err := target.Client.Patch(ctx, node, patch); err != nil {
			return fmt.Errorf("set device cordons on %s: %w", nodeName, err)
		}
	}

	target.Labels = node.Labels
	target.Annotations = node.Annotations

	return nil
}
