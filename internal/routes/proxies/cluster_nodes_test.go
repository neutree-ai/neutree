package proxies

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
)

func TestValidateClusterNodeConfigurations(t *testing.T) {
	manager := accelerator.NewManager()
	spec := &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.3.0",
		Nodes: []v1.ClusterNodeSpec{
			{Name: "first", Disable: true},
			{Name: "second", Labels: map[string]string{"neutree.ai/team": "blue"}},
		}}
	require.NoError(t, validateClusterNodeConfigurations(manager, nil, spec))

	spec.Nodes[1].Labels = map[string]string{plugin.NvidiaGPUVirtualizationLabelKey: "true"}
	require.ErrorContains(t, validateClusterNodeConfigurations(manager, nil, spec), plugin.NvidiaGPUVirtualizationLabelKey)
	spec.Nodes[1].Labels = nil
	spec.Nodes[1].Name = "first"
	require.ErrorContains(t, validateClusterNodeConfigurations(manager, nil, spec), "unique")
	spec.Type = v1.SSHClusterType
	require.ErrorContains(t, validateClusterNodeConfigurations(manager, nil, spec), "only supported on Kubernetes clusters")
}

func TestValidateNodeLabels(t *testing.T) {
	reserved := sets.New("neutree.ai/system")
	for _, test := range []struct {
		name, key, value string
		wantErr          string
	}{
		{"custom label", "neutree.ai/team", "blue", ""},
		{"empty value", "neutree.ai/empty", "", ""},
		{"external prefix", "kubernetes.io/hostname", "host", "must start with neutree.ai/"},
		{"lookalike prefix", "neutree.ai.example/team", "blue", "must start with neutree.ai/"},
		{"missing name", "neutree.ai/", "empty", "invalid node label key"},
		{"invalid value", "neutree.ai/team", "bad value", "invalid value for node label"},
		{"reserved key", "neutree.ai/system", "true", "is reserved"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateNodeLabels("worker", map[string]string{test.key: test.value}, reserved)
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, test.wantErr)
			require.ErrorContains(t, err, test.key)
			require.ErrorContains(t, err, "worker")
		})
	}
}
