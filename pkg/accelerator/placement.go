package accelerator

import (
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func HAMiPlacementCompatibility() FeatureCompatibility {
	return FeatureCompatibility{
		ClusterTypes:           []string{v1.KubernetesClusterType},
		MinClusterVersion:      "v1.3.0",
		RequiresVirtualization: true,
	}
}

type DevicePlacement struct {
	Resource   corev1.ResourceName
	ScopeLabel string
	AllowKey   string
	ExcludeKey string
	IDs        []string
}

type DevicePlacementConverter interface {
	DevicePlacement(input ConvertInput, ids []string) (DevicePlacement, error)
}

func (policy DevicePlacement) ApplyAnnotations(pod *corev1.PodTemplateSpec) error {
	allow, restricted := pod.Annotations[policy.AllowKey]
	allowed := strings.Split(allow, ",")
	excluded := strings.Split(pod.Annotations[policy.ExcludeKey], ",")

	for _, id := range policy.IDs {
		if (restricted && !slices.Contains(allowed, id)) || slices.Contains(excluded, id) {
			return fmt.Errorf("device %q conflicts with template constraints", id)
		}
	}

	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}

	pod.Annotations[policy.AllowKey] = strings.Join(policy.IDs, ",")

	return nil
}

func ResolveDevicePlacement(converter ResourceConverter, input ConvertInput, groups []v1.DeviceSelector) (DevicePlacement, error) {
	provider, supported := converter.(DevicePlacementConverter)
	if !supported {
		return DevicePlacement{}, fmt.Errorf("accelerator plugin does not support device selection")
	}

	var ids []string
	for _, group := range groups {
		ids = append(ids, group.IDs...)
	}

	if len(ids) == 0 {
		return DevicePlacement{}, fmt.Errorf("device selection requires a non-empty pool")
	}

	policy, err := provider.DevicePlacement(input, ids)
	if err != nil {
		return DevicePlacement{}, fmt.Errorf("convert device placement: %w", err)
	}

	if policy.Resource == "" || policy.ScopeLabel == "" || policy.AllowKey == "" || policy.ExcludeKey == "" || !slices.Equal(policy.IDs, ids) {
		return DevicePlacement{}, fmt.Errorf("accelerator plugin returned incomplete or inconsistent device constraints")
	}

	return policy, nil
}
