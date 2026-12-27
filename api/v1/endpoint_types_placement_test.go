package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeEndpointPlacement(t *testing.T) {
	var spec EndpointSpec
	require.Error(t, json.Unmarshal([]byte(`{"placement":{"node":"node-a"}}`), &spec))
	require.NoError(t, json.Unmarshal([]byte(`{"placement":{"node_selector":{"pool":"inference"},"device_selector":[
		{"node":"node-b","ids":["d","c"]},{"node":"node-a","ids":["b","a"]}]}}`), &spec))
	spec.NormalizePlacement()
	require.Equal(t, "inference", spec.Placement.NodeSelector["pool"])
	require.Equal(t, []DeviceSelector{{Node: "node-a", IDs: []string{"a", "b"}}, {Node: "node-b", IDs: []string{"c", "d"}}}, spec.Placement.DeviceSelector)
	require.Equal(t, []string{"a", "b", "c", "d"}, spec.Placement.DeviceIDs())
}
