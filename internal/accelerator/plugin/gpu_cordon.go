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

func getDeviceCordonNode(ctx context.Context, dc *accelerator.DeviceCordonContext, nodeName string) (*corev1.Node, error) {
	if dc == nil || dc.Client == nil {
		return nil, fmt.Errorf("Kubernetes client is required for NVIDIA device scheduling on node %s", nodeName)
	}

	node := &corev1.Node{}
	if err := dc.Client.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return nil, fmt.Errorf("get node %s for device scheduling: %w", nodeName, err)
	}

	// Only HAMi-managed nodes support cordons, including when clearing a stale policy.
	if node.Labels[NvidiaGPUVirtualizationLabelKey] != "true" {
		return nil, fmt.Errorf("%s: %w", nodeName, accelerator.ErrDeviceCordonUnavailable)
	}

	return node, nil
}

func (*GPUAcceleratorPlugin) DeviceCordonStatus(ctx context.Context, dc *accelerator.DeviceCordonContext, nodeName string) ([]string, error) {
	node, err := getDeviceCordonNode(ctx, dc, nodeName)
	if err != nil {
		return nil, err
	}

	return deviceCordonsFromNode(node), nil
}

func deviceCordonsFromNode(node *corev1.Node) []string {
	var disabled []string

	for id := range strings.SplitSeq(node.Annotations[deviceCordonAnnotation], ",") {
		if id = strings.TrimSpace(id); id != "" {
			disabled = append(disabled, id)
		}
	}

	return disabled
}

func (plugin *GPUAcceleratorPlugin) SetDeviceCordons(
	ctx context.Context, dc *accelerator.DeviceCordonContext, nodeName string, deviceIDs []string,
) ([]string, error) {
	node, err := getDeviceCordonNode(ctx, dc, nodeName)
	if err != nil {
		return nil, err
	}

	// Disappearing hardware must not prevent cleanup of its existing cordons.
	if len(deviceIDs) > 0 && !plugin.MatchNode(node.Labels) {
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
		if err := dc.Client.Patch(ctx, node, patch); err != nil {
			return nil, fmt.Errorf("set device cordons on %s: %w", nodeName, err)
		}
	}

	return deviceCordonsFromNode(node), nil
}
