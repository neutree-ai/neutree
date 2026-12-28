package accelerator

import (
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

type Feature string

const (
	FeatureDeviceCordon              Feature = "device_cordon"
	FeatureAcceleratorVirtualization Feature = "accelerator_virtualization"
)

var explicitClusterFeatures = map[Feature]func(*v1.ClusterSpec) bool{
	FeatureAcceleratorVirtualization: (*v1.ClusterSpec).AcceleratorVirtualizationEnabled,
}

// Enabled checks only the cluster setting. Features without an explicit switch
// still require plugin support and a compatible cluster.
func (feature Feature) Enabled(cluster *v1.Cluster) bool {
	enabled, explicit := explicitClusterFeatures[feature]
	return !explicit || enabled(cluster.Spec)
}

type FeatureCompatibility struct {
	ClusterTypes      []string  `json:"cluster_types"`
	MinClusterVersion string    `json:"min_cluster_version"`
	RequireFeatures   []Feature `json:"require_features,omitempty"`
}

type Capabilities map[Feature]FeatureCompatibility

type CapabilityProvider interface {
	Capabilities() Capabilities
}

func (rule FeatureCompatibility) SupportsVersion(clusterVersion string) bool {
	floor, err := semver.NewVersion(rule.MinClusterVersion)
	if err != nil {
		return false
	}

	version, err := semver.NewVersion(strings.TrimSpace(clusterVersion))
	if err != nil {
		return false
	}

	return !version.LessThan(floor)
}

func (rule FeatureCompatibility) SupportsCluster(cluster *v1.Cluster) bool {
	return cluster.Status != nil && slices.Contains(rule.ClusterTypes, cluster.Spec.Type) && rule.SupportsVersion(cluster.Status.Version)
}

func (rule FeatureCompatibility) Supports(cluster *v1.Cluster) bool {
	if !rule.SupportsCluster(cluster) {
		return false
	}

	for _, feature := range rule.RequireFeatures {
		if !feature.Enabled(cluster) {
			return false
		}
	}

	return true
}
