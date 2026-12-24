package accelerator

import (
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

type Feature string

const FeatureDeviceCordon Feature = "device_cordon"

type FeatureCompatibility struct {
	ClusterTypes           []string `json:"cluster_types"`
	ClusterVersion         string   `json:"cluster_version"`
	RequiresVirtualization bool     `json:"requires_virtualization"`
}

type Capabilities map[Feature]FeatureCompatibility

type CapabilityProvider interface {
	Capabilities() Capabilities
}

func (rule FeatureCompatibility) versionFloor() (*semver.Version, bool) {
	value, ok := strings.CutPrefix(rule.ClusterVersion, ">")
	if !ok {
		return nil, false
	}

	value, inclusive := strings.CutPrefix(value, "=")

	floor, err := semver.NewVersion(value)
	if err != nil {
		return nil, false
	}

	return floor, inclusive
}

func (rule FeatureCompatibility) Valid() bool {
	floor, _ := rule.versionFloor()

	return floor != nil && len(rule.ClusterTypes) > 0 && !slices.Contains(rule.ClusterTypes, "")
}

func (rule FeatureCompatibility) Supports(cluster *v1.Cluster) bool {
	if cluster == nil || cluster.Spec == nil || cluster.Status == nil ||
		!slices.Contains(rule.ClusterTypes, cluster.Spec.Type) ||
		(rule.RequiresVirtualization && !cluster.Spec.AcceleratorVirtualizationEnabled()) {
		return false
	}

	version, err := semver.NewVersion(strings.TrimSpace(cluster.Status.Version))
	if err != nil {
		return false
	}

	floor, inclusive := rule.versionFloor()

	return floor != nil && (floor.LessThan(version) || (inclusive && floor.Equal(version)))
}
