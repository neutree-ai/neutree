package accelerator

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestDevicePlacementRespectsTemplate(t *testing.T) {
	policy := DevicePlacement{AllowKey: "allowed", ExcludeKey: "excluded", IDs: []string{"a", "b"}}
	for _, test := range []struct {
		name        string
		annotations map[string]string
		conflict    bool
	}{
		{"unrestricted", nil, false},
		{"narrower selection", map[string]string{"allowed": "a,b,c", "excluded": "c"}, false},
		{"additional device", map[string]string{"allowed": "a"}, true},
		{"excluded device", map[string]string{"excluded": "b"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pod := &corev1.PodTemplateSpec{}
			pod.Annotations = test.annotations
			err := policy.ApplyAnnotations(pod)
			if test.conflict {
				require.ErrorContains(t, err, "conflicts")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "a,b", pod.Annotations["allowed"])
		})
	}
}
