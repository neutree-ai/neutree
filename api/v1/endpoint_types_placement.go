package v1

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

func (placement *Placement) UnmarshalJSON(raw []byte) error {
	type fields Placement

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()

	return decoder.Decode((*fields)(placement))
}

// Empty selectors clear placement, including when a signed spec is serialized.
func (placement *Placement) IsZero() bool {
	return placement == nil || len(placement.NodeSelector)+len(placement.DeviceSelector) == 0
}

// Device selection is unordered. Rendering and comparison must not reorder the stored spec.
func (placement *Placement) Sorted() *Placement {
	if placement.IsZero() {
		return nil
	}

	sorted := &Placement{}
	if len(placement.NodeSelector) > 0 {
		sorted.NodeSelector = maps.Clone(placement.NodeSelector)
	}

	for _, group := range placement.DeviceSelector {
		group.IDs = slices.Sorted(slices.Values(group.IDs))
		sorted.DeviceSelector = append(sorted.DeviceSelector, group)
	}

	slices.SortFunc(sorted.DeviceSelector, func(left, right DeviceSelector) int {
		return strings.Compare(left.Node, right.Node)
	})

	return sorted
}

func (placement *Placement) DeviceIDs() []string {
	var ids []string
	for _, group := range placement.DeviceSelector {
		ids = append(ids, group.IDs...)
	}

	return ids
}
