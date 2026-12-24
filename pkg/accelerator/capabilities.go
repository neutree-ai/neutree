package accelerator

import (
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

type Feature string

const (
	FeatureDeviceCordon  Feature = "device_cordon"
	CordonClusterVersion string  = ">1.3.0"
)

type FeatureCompatibility struct {
	ClusterTypes           []string `json:"cluster_types"`
	ClusterVersion         string   `json:"cluster_version"`
	RequiresVirtualization bool     `json:"requires_virtualization"`
}

type Capabilities map[Feature]FeatureCompatibility

type CapabilityProvider interface {
	Capabilities() Capabilities
}

func (rule FeatureCompatibility) SupportsVersion(clusterVersion string) bool {
	value, ok := strings.CutPrefix(rule.ClusterVersion, ">")
	if !ok {
		return false
	}

	value, inclusive := strings.CutPrefix(value, "=")

	floor, err := semver.NewVersion(value)
	if err != nil {
		return false
	}

	version, err := semver.NewVersion(strings.TrimSpace(clusterVersion))
	if err != nil {
		return false
	}

	return floor.LessThan(version) || (inclusive && floor.Equal(version))
}

func (rule FeatureCompatibility) Supports(cluster *v1.Cluster) bool {
	if cluster == nil || cluster.Spec == nil || cluster.Status == nil ||
		!slices.Contains(rule.ClusterTypes, cluster.Spec.Type) ||
		(rule.RequiresVirtualization && !cluster.Spec.AcceleratorVirtualizationEnabled()) {
		return false
	}

	return rule.SupportsVersion(cluster.Status.Version)
}
