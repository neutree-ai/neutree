package accelerator

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func HAMiPlacementCompatibility() FeatureCompatibility {
	return FeatureCompatibility{
		ClusterTypes:           []string{v1.KubernetesClusterType},
		MinClusterVersion:      MinVirtualizationClusterVersion + "-0",
		RequiresVirtualization: true,
	}
}

type DevicePlacement struct {
	Resource        corev1.ResourceName
	ScopeLabel      string
	RegistrationKey string
	AllocationKey   string
	AllowKey        string
	ExcludeKey      string
	AllowedIDs      string
}

type DevicePlacementConverter interface {
	DevicePlacement(input ConvertInput, ids []string) (DevicePlacement, error)
}

func (policy DevicePlacement) EligibleIDs(node *corev1.Node, annotations map[string]string, requested []string) ([]string, error) {
	allow, restricted := annotations[policy.AllowKey]
	allowed := strings.Split(allow, ",")
	excluded := strings.Split(annotations[policy.ExcludeKey], ",")
	ids := slices.DeleteFunc(slices.Clone(requested), func(id string) bool {
		return (restricted && !slices.Contains(allowed, id)) || slices.Contains(excluded, id)
	})

	if len(ids) == 0 {
		return nil, nil
	}

	var registered []struct {
		ID string `json:"id"`
	}

	if err := json.Unmarshal([]byte(node.Annotations[policy.RegistrationKey]), &registered); err != nil {
		return nil, fmt.Errorf("read HAMi registration %s on %s: %w", policy.RegistrationKey, node.Name, err)
	}

	identities := make(map[string]bool, len(registered))
	for _, device := range registered {
		identities[device.ID] = true
	}

	for _, id := range ids {
		if !identities[id] {
			return nil, fmt.Errorf("device %q is not registered with HAMi on %s", id, node.Name)
		}
	}

	return ids, nil
}

func (policy DevicePlacement) AllocatedIDs(annotations map[string]string) map[string]bool {
	allocated := make(map[string]bool)

	for entry := range strings.SplitSeq(annotations[policy.AllocationKey], ";") {
		for part := range strings.SplitSeq(entry, ":") {
			fields := strings.Split(part, ",")
			if len(fields) == 4 {
				allocated[strings.TrimSpace(fields[0])] = true
			}
		}
	}

	return allocated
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

	selection, err := provider.DevicePlacement(input, ids)
	if err != nil {
		return DevicePlacement{}, fmt.Errorf("convert device placement: %w", err)
	}

	if selection.Resource == "" || selection.ScopeLabel == "" || selection.RegistrationKey == "" ||
		selection.AllocationKey == "" || selection.AllowKey == "" || selection.ExcludeKey == "" ||
		selection.AllowedIDs != strings.Join(ids, ",") {
		return DevicePlacement{}, fmt.Errorf("accelerator plugin returned incomplete or inconsistent device constraints")
	}

	return selection, nil
}
