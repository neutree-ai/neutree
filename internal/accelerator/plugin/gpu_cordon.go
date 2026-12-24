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
			MinClusterVersion:      accelerator.MinDeviceCordonClusterVersion,
			RequiresVirtualization: true,
		},
	}
}

func (*GPUAcceleratorPlugin) MatchNode(labels map[string]string) bool {
	return labels[NvidiaGPUDiscoveryLabelKey] == NvidiaGPUDiscoveryLabelValue
}

func (*GPUAcceleratorPlugin) DeviceCordonStatus(_ *accelerator.DeviceCordonContext, nodeName string, labels, annotations map[string]string) ([]string, error) {
	if labels[NvidiaGPUVirtualizationLabelKey] != "true" {
		return nil, fmt.Errorf("%s: %w", nodeName, accelerator.ErrDeviceCordonUnavailable)
	}

	var disabled []string

	for id := range strings.SplitSeq(annotations[deviceCordonAnnotation], ",") {
		if id = strings.TrimSpace(id); id != "" {
			disabled = append(disabled, id)
		}
	}

	return disabled, nil
}

func (plugin *GPUAcceleratorPlugin) SetDeviceCordons(
	ctx context.Context, dc *accelerator.DeviceCordonContext, nodeName string, deviceIDs []string, writer client.Client,
) ([]string, error) {
	node := &corev1.Node{}

	if err := writer.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return nil, fmt.Errorf("get node %s for device scheduling: %w", nodeName, err)
	}

	// Only HAMi-managed nodes accept device cordons. Recheck scope because it may have changed since discovery.
	if node.Labels[NvidiaGPUVirtualizationLabelKey] != "true" || (len(deviceIDs) > 0 && !plugin.MatchNode(node.Labels)) {
		return nil, fmt.Errorf("node %s is outside device scheduling scope: %w", nodeName, accelerator.ErrDeviceCordonUnavailable)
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
		if err := writer.Patch(ctx, node, patch); err != nil {
			return nil, fmt.Errorf("set device cordons on %s: %w", nodeName, err)
		}
	}

	return plugin.DeviceCordonStatus(dc, nodeName, node.Labels, node.Annotations)
}
