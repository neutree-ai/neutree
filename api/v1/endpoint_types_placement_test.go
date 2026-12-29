package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPlacementDecoding(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want *Placement
	}{
		{name: "null", raw: `null`},
		{name: "empty object", raw: `{}`},
		{name: "empty device selector", raw: `{"device_selector":[]}`},
		{name: "null node selector", raw: `{"node_selector":null}`},
		{name: "unknown field only", raw: `{"node":"node-a"}`},
		{
			name: "ignore unknown fields and retain both selectors",
			raw:  `{"extra":true,"node_selector":{"pool":"inference"},"device_selector":[{"node":"node-a","ids":["b","a"],"extra":true}]}`,
			want: &Placement{
				NodeSelector:   map[string]string{"pool": "inference"},
				DeviceSelector: []DeviceSelector{{Node: "node-a", IDs: []string{"b", "a"}}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var placement *Placement
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &placement))
			if tc.want == nil {
				require.True(t, placement.IsZero())
				return
			}
			require.Equal(t, tc.want, placement)
		})
	}
}

func TestSortedPlacement(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    *Placement
		wantIDs []string
	}{
		{name: "empty placement", raw: `{}`},
		{
			name: "sort by node then by device ID within each node",
			raw: `{"node_selector":{"pool":"inference"},"device_selector":[
				{"node":"node-b","ids":["c","a"]},{"node":"node-a","ids":["d","b"]}]}`,
			want: &Placement{
				NodeSelector: map[string]string{"pool": "inference"},
				DeviceSelector: []DeviceSelector{
					{Node: "node-a", IDs: []string{"b", "d"}},
					{Node: "node-b", IDs: []string{"a", "c"}},
				},
			},
			wantIDs: []string{"b", "d", "a", "c"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var placement Placement
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &placement))
			sorted := placement.Sorted()
			require.Equal(t, tc.want, sorted)
			if sorted != nil {
				require.Equal(t, tc.wantIDs, sorted.DeviceIDs())
			}
			if sorted != nil && sorted.NodeSelector != nil {
				sorted.NodeSelector["pool"] = "other"
			}
			original, err := json.Marshal(placement)
			require.NoError(t, err)
			require.JSONEq(t, tc.raw, string(original))
		})
	}
}
