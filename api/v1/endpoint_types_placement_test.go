package v1

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSortedPlacement(t *testing.T) {
	cases := []struct {
		name  string
		input Placement
		want  *Placement
	}{
		{name: "empty placement"},
		{
			name: "sort nodes and their device IDs independently",
			input: Placement{
				NodeSelector: map[string]string{"pool": "inference"},
				DeviceSelector: []DeviceSelector{
					{Node: "node-b", IDs: []string{"c", "a"}},
					{Node: "node-a", IDs: []string{"d", "b"}},
				},
			},
			want: &Placement{
				NodeSelector: map[string]string{"pool": "inference"},
				DeviceSelector: []DeviceSelector{
					{Node: "node-a", IDs: []string{"b", "d"}},
					{Node: "node-b", IDs: []string{"a", "c"}},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			originalIDs := tc.input.DeviceIDs()
			sorted := tc.input.Sorted()
			require.Equal(t, tc.want, sorted)
			require.Equal(t, originalIDs, tc.input.DeviceIDs())
			if sorted != nil && sorted.NodeSelector != nil {
				sorted.NodeSelector["pool"] = "other"
				require.Equal(t, tc.want.NodeSelector, tc.input.NodeSelector)
			}
		})
	}
}
