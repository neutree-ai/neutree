package accelerator

import (
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

type Feature string

const (
	FeatureDeviceCordon    Feature = "device_cordon"
	FeatureDevicePlacement Feature = "device_placement"
)

type FeatureCompatibility struct {
	ClusterTypes           []string `json:"cluster_types"`
	MinClusterVersion      string   `json:"min_cluster_version"`
	RequiresVirtualization bool     `json:"requires_virtualization"`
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
	return rule.SupportsCluster(cluster) && (!rule.RequiresVirtualization || cluster.Spec.AcceleratorVirtualizationEnabled())
}
