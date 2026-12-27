package accelerator

import (
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

type Capability string

const (
	CapabilityDeviceCordon    Capability = "device_cordon"
	CapabilityDevicePlacement Capability = "device_placement"
	CapabilityVirtualization  Capability = "accelerator_virtualization"
)

// Capabilities without a cluster switch need no opt-in. Plugin support is separate.
func (capability Capability) Enabled(cluster *v1.Cluster) bool {
	return capability != CapabilityVirtualization || cluster.Spec.AcceleratorVirtualizationEnabled()
}

type CapabilityRequirements struct {
	ClusterTypes      []string     `json:"cluster_types"`
	MinClusterVersion string       `json:"min_cluster_version"`
	Requires          []Capability `json:"requires,omitempty"`
}

type Capabilities map[Capability]CapabilityRequirements

type CapabilityProvider interface {
	Capabilities() Capabilities
}

// Plugins with product or device-specific restrictions can narrow the advertised cluster support.
type DevicePlacementValidator interface {
	ValidateDevicePlacement(cluster *v1.Cluster, resources *v1.ResourceSpec, deviceIDs []string) error
}

// Cleanup still needs to reach the running scheduler after a prerequisite is disabled.
func (requirements CapabilityRequirements) SupportsCluster(cluster *v1.Cluster) bool {
	if cluster.Status == nil || !slices.Contains(requirements.ClusterTypes, cluster.Spec.Type) {
		return false
	}

	minimum, err := semver.NewVersion(requirements.MinClusterVersion)
	if err != nil {
		return false
	}

	running, err := semver.NewVersion(strings.TrimSpace(cluster.Status.Version))

	return err == nil && !running.LessThan(minimum)
}

func (requirements CapabilityRequirements) Supports(cluster *v1.Cluster) bool {
	if !requirements.SupportsCluster(cluster) {
		return false
	}

	for _, dependency := range requirements.Requires {
		if !dependency.Enabled(cluster) {
			return false
		}
	}

	return true
}
