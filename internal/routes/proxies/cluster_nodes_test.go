package proxies

import (
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/accelerator"
)

func TestValidateClusterNodeConfigurations(t *testing.T) {
	manager := accelerator.NewManager()
	spec := &v1.ClusterSpec{Type: v1.KubernetesClusterType, Version: "v1.3.0",
		Nodes: []v1.ClusterNodeSpec{
			{Name: "first", Disable: true},
			{Name: "second", Labels: map[string]string{"team": "blue"}},
		}}
	require.NoError(t, validateClusterNodeConfigurations(manager, nil, spec))

	spec.Nodes[1].Labels = map[string]string{"kubernetes.io/hostname": "host"}
	err := validateClusterNodeConfigurations(manager, nil, spec)
	require.ErrorContains(t, err, "second")
	require.NotContains(t, err.Error(), "kubernetes.io/hostname")
	spec.Nodes[1].Labels = nil
	spec.Nodes[1].Name = "first"
	require.ErrorContains(t, validateClusterNodeConfigurations(manager, nil, spec), "unique")
	spec.Type = v1.SSHClusterType
	require.ErrorContains(t, validateClusterNodeConfigurations(manager, nil, spec), "only supported on Kubernetes clusters")
}

func TestValidateNodeLabels(t *testing.T) {
	for _, test := range []struct {
		name, key, value string
		wantErr          string
	}{
		{"custom label", "team", "blue", ""},
		{"empty value", "rack", "", ""},
		{"qualified key", "kubernetes.io/hostname", "host", "must not contain"},
		{"missing name", "", "empty", "invalid node label key"},
		{"invalid name", "my team", "blue", "invalid node label key"},
		{"invalid value", "team", "bad value", "invalid value for node label"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateNodeLabels(map[string]string{test.key: test.value})
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}

			require.ErrorContains(t, err, test.wantErr)
		})
	}
}
