package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPlacementDecoding(t *testing.T) {
	var spec EndpointSpec
	require.ErrorContains(t, json.Unmarshal([]byte(`{"placement":{"node":"node-a"}}`), &spec), "unknown field")
	for _, raw := range []string{`null`, `{}`, `{"device_selector":[]}`, `{"node_selector":null}`} {
		t.Run(raw, func(t *testing.T) {
			var placement *Placement
			require.NoError(t, json.Unmarshal([]byte(raw), &placement))
			require.True(t, placement.IsZero())
		})
	}
}

func TestSortedPlacement(t *testing.T) {
	var spec EndpointSpec
	require.NoError(t, json.Unmarshal([]byte(`{"placement":{"node_selector":{"pool":"inference"},"device_selector":[
		{"node":"node-b","ids":["d","c"]},{"node":"node-a","ids":["b","a"]}]}}`), &spec))
	sorted := spec.Placement.Sorted()
	require.Equal(t, "inference", sorted.NodeSelector["pool"])
	require.Equal(t, []DeviceSelector{{Node: "node-a", IDs: []string{"a", "b"}}, {Node: "node-b", IDs: []string{"c", "d"}}}, sorted.DeviceSelector)
	require.Equal(t, []string{"a", "b", "c", "d"}, sorted.DeviceIDs())
	sorted.NodeSelector["pool"] = "other"
	require.Equal(t, "inference", spec.Placement.NodeSelector["pool"])
	require.Equal(t, []string{"d", "c", "b", "a"}, spec.Placement.DeviceIDs())
	require.Nil(t, (&Placement{}).Sorted())
}
