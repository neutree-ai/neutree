package version

import (
	"fmt"
	"strings"

	"github.com/neutree-ai/neutree/internal/component"
	"github.com/neutree-ai/neutree/internal/semver"
)

const MinVirtualizationClusterVersion = "v1.1.0"

const (
	HAMiImageRegistry      = "docker.io"
	HAMiImageRepository    = "projecthami/hami"
	HAMiExtenderRepository = "neutree/hami"
	HAMiP1ImageTag         = "v2.10.0-p1"
	// P2 retains P1's init-container fix and backports HAMi #3332 to refresh
	// the scheduler cache when only the device cordon annotation changes.
	HAMiP2ImageTag    = "v2.10.0-p2"
	HAMiP2UpgradeGate = "v1.3.1-0"
)

type HAMiImageProfile struct {
	ChartVersion           string
	ExtenderRepository     string
	ExtenderTag            string
	DevicePluginRepository string
	DevicePluginTag        string
}

type hamiImageTier struct {
	minClusterVersion string
	profile           HAMiImageProfile
}

// Newest first. P1 and P2 use the same chart, but only P2 refreshes device
// scheduling when a cordon changes without a change to the device inventory.
var hamiImageTiers = []hamiImageTier{
	{
		minClusterVersion: HAMiP2UpgradeGate,
		profile: HAMiImageProfile{
			ChartVersion:           component.V130HAMI,
			ExtenderRepository:     HAMiExtenderRepository,
			ExtenderTag:            HAMiP2ImageTag,
			DevicePluginRepository: HAMiImageRepository,
			DevicePluginTag:        component.V130HAMI,
		},
	},
	// HAMi v2.10.0's scheduler extender uses the P1 build because upstream
	// PR #2900 fixes positional allocation slots for regular init containers
	// when node device types are model-specific (for example, NVIDIA-L20) but
	// Pod requests use the generic NVIDIA resource type. The device-plugin and
	// monitor keep the original v2.10.0 image because the fix is scheduler-side.
	{
		minClusterVersion: HAMiV210UpgradeGate,
		profile: HAMiImageProfile{
			ChartVersion:           component.V130HAMI,
			ExtenderRepository:     HAMiExtenderRepository,
			ExtenderTag:            HAMiP1ImageTag,
			DevicePluginRepository: HAMiImageRepository,
			DevicePluginTag:        component.V130HAMI,
		},
	},
	{
		minClusterVersion: MinVirtualizationClusterVersion,
		profile: HAMiImageProfile{
			ChartVersion:           component.HAMi,
			ExtenderRepository:     HAMiImageRepository,
			ExtenderTag:            component.HAMi,
			DevicePluginRepository: HAMiImageRepository,
			DevicePluginTag:        component.HAMi,
		},
	},
}

func SupportsVirtualizationClusterVersion(version string) (bool, error) {
	version = strings.TrimSpace(version)
	if version == "" {
		return false, nil
	}

	baseVersion, err := semver.BaseVersion(version)
	if err != nil {
		return false, err
	}

	lessThanMinVersion, err := semver.LessThan(baseVersion, MinVirtualizationClusterVersion)
	if err != nil {
		return false, err
	}

	return !lessThanMinVersion, nil
}

// SelectHAMiImageProfile uses the target cluster release so its prereleases
// deploy the same chart and images as the corresponding stable release.
func SelectHAMiImageProfile(clusterVersion string) (HAMiImageProfile, error) {
	baseVersion, err := semver.BaseVersion(strings.TrimSpace(clusterVersion))
	if err != nil {
		return HAMiImageProfile{}, err
	}

	if baseVersion != "" {
		for _, tier := range hamiImageTiers {
			belowMinimum, err := semver.LessThan(baseVersion, tier.minClusterVersion)
			if err != nil {
				return HAMiImageProfile{}, err
			}

			if !belowMinimum {
				return tier.profile, nil
			}
		}
	}

	return HAMiImageProfile{}, fmt.Errorf("spec.accelerator_virtualization requires cluster version >= %s", MinVirtualizationClusterVersion)
}
