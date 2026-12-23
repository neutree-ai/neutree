package proxies

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestValidateNodeCordons(t *testing.T) {
	const timestamp = "2026-12-17T10:00:00Z"
	for _, test := range []struct {
		name, version, wantError  string
		external, restore, static bool
	}{
		{name: "CPU node without virtualization", version: "v1.4.0-alpha.3"},
		{name: "external cordon", version: "v1.4.0", external: true, wantError: "already cordoned"},
		{name: "upgrade not running yet", version: "v1.3.0", wantError: "greater than"},
		{name: "missing node after rollback", restore: true},
		{name: "static worker", version: "v1.4.0", static: true, wantError: "Kubernetes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.4.0"}
			if test.static {
				spec.Type = v1.SSHClusterType
			}

			info := &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
				"worker": {Unschedulable: &test.external},
			}}
			next := spec
			next.Nodes = &[]v1.ClusterNodeSpec{{Name: "worker", Disable: true}}
			if test.restore {
				spec.Nodes = next.Nodes
				next.Nodes = &[]v1.ClusterNodeSpec{}
				info = nil
			}

			err := validateClusterCordons(&ValidationInput[v1.Cluster]{
				Current: &v1.Cluster{Metadata: &v1.Metadata{UpdateTimestamp: timestamp}, Spec: &spec,
					Status: &v1.ClusterStatus{Version: test.version, ResourceInfo: info}},
				New:         &v1.Cluster{Spec: &next},
				QueryParams: url.Values{"metadata->>update_timestamp": {"eq." + timestamp}},
			})
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				return
			}

			require.NoError(t, err)
			if !test.restore {
				require.Equal(t, []string{}, (*next.Nodes)[0].CordonDevices)
			}
		})
	}
}

func TestValidateDeviceCordons(t *testing.T) {
	const timestamp = "2026-12-16T10:00:00Z"
	for _, test := range []struct {
		name, version, target, wantError string
		restore, stale, disabled, static bool
	}{
		{name: "registered busy GPU", version: "v1.3.1", target: "GPU-a"},
		{name: "physical GPU on another node", version: "v1.3.1", target: "GPU-b", wantError: "not available"},
		{name: "upgrade pending", version: "v1.3.0", target: "GPU-a", wantError: "greater than"},
		{name: "missing concurrency condition", version: "v1.3.1", target: "GPU-a", stale: true, wantError: "refresh"},
		{name: "restore missing card", version: "v1.3.1", restore: true},
		{name: "virtualization off", version: "v1.3.1", target: "GPU-a", disabled: true, wantError: "virtualization enabled"},
		{name: "static cluster", version: "v1.3.1", target: "GPU-a", static: true, disabled: true, wantError: "Kubernetes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			usable := true
			spec := v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.3.1", AcceleratorVirtualization: &v1.AcceleratorVirtualizationSpec{Enabled: !test.disabled}}
			if test.static {
				spec.Type = v1.SSHClusterType
			}
			current := &v1.Cluster{
				Metadata: &v1.Metadata{UpdateTimestamp: timestamp}, Spec: &spec,
				Status: &v1.ClusterStatus{
					Version: test.version, ComponentStatus: map[string]*v1.ComponentStatus{v1.ComponentStatusAcceleratorVirtualizationKey: {Phase: v1.ComponentPhaseReady}},
					ResourceInfo: &v1.ClusterResources{NodeResources: map[string]*v1.NodeResourceStatus{
						"worker": {Devices: []*v1.DeviceResource{{UUID: "GPU-a", Usable: &usable, Available: &v1.DeviceResourcePool{}}}},
						"other":  {Devices: []*v1.DeviceResource{{UUID: "GPU-b", Usable: &usable}}},
					}},
				},
			}
			next := spec
			next.Nodes = &[]v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{test.target}}}
			if test.restore {
				spec.Nodes = &[]v1.ClusterNodeSpec{{Name: "worker", CordonDevices: []string{"GPU-lost"}}}
				next.Nodes = &[]v1.ClusterNodeSpec{}
			}
			input := &ValidationInput[v1.Cluster]{Current: current, New: &v1.Cluster{Spec: &next}, QueryParams: url.Values{}}
			if !test.stale {
				input.QueryParams.Set("metadata->>update_timestamp", "eq."+timestamp)
			}
			err := validateClusterCordons(input)
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
