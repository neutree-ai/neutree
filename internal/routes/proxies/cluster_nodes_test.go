package proxies

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
	"github.com/neutree-ai/neutree/internal/accelerator/plugin"
)

func TestValidateClusterNodePolicies(t *testing.T) {
	manager := accelerator.NewManager()
	spec := &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.3.0",
		Nodes: []v1.ClusterNodeSpec{
			{Name: "first", Disable: true},
			{Name: "second", Labels: map[string]string{"neutree.ai/team": "blue"}},
		}}
	require.NoError(t, validateClusterNodePolicies(manager, nil, spec))

	spec.Nodes[1].Labels = map[string]string{plugin.NvidiaGPUVirtualizationLabelKey: "true"}
	require.ErrorContains(t, validateClusterNodePolicies(manager, nil, spec), plugin.NvidiaGPUVirtualizationLabelKey)
	spec.Nodes[1].Labels = nil
	spec.Nodes[1].Name = "first"
	require.ErrorContains(t, validateClusterNodePolicies(manager, nil, spec), "unique")
	spec.Type = v1.SSHClusterType
	require.ErrorContains(t, validateClusterNodePolicies(manager, nil, spec), "only supported on Kubernetes clusters")
}

func TestValidateClusterNodeLabels(t *testing.T) {
	reserved := sets.New("neutree.ai/system")
	for _, test := range []struct {
		key, value string
		valid      bool
	}{
		{"neutree.ai/team", "blue", true},
		{"neutree.ai/empty", "", true},
		{"kubernetes.io/hostname", "host", false},
		{"neutree.ai.example/team", "blue", false},
		{"neutree.ai/", "empty", false},
		{"neutree.ai/team", "bad value", false},
		{"neutree.ai/system", "true", false},
	} {
		policy := v1.ClusterNodeSpec{Name: "worker", Labels: map[string]string{test.key: test.value}}
		err := validateClusterNodeLabels(policy, reserved)
		if test.valid {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, test.key)
		}
	}
}
