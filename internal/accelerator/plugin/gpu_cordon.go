package plugin

import (
	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/pkg/accelerator"
)

var _ accelerator.CapabilityProvider = (*GPUAcceleratorPlugin)(nil)

func (*GPUAcceleratorPlugin) Capabilities() accelerator.Capabilities {
	return accelerator.Capabilities{
		accelerator.FeatureDeviceCordon: {
			ClusterTypes:      []string{v1.KubernetesClusterType},
			MinClusterVersion: "1.3.1-0",
			RequireFeatures:   []accelerator.Feature{accelerator.FeatureAcceleratorVirtualization},
		},
	}
}
