package v1

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

func (placement *Placement) UnmarshalJSON(raw []byte) error {
	type fields Placement

	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()

	return decoder.Decode((*fields)(placement))
}

func (spec *EndpointSpec) NormalizePlacement() {
	placement := spec.Placement
	if placement == nil || len(placement.NodeSelector)+len(placement.DeviceSelector) == 0 {
		spec.Placement = nil
		return
	}

	for _, group := range placement.DeviceSelector {
		slices.Sort(group.IDs)
	}

	slices.SortFunc(placement.DeviceSelector, func(left, right DeviceSelector) int {
		return strings.Compare(left.Node, right.Node)
	})
}

func (placement *Placement) DeviceIDs() []string {
	var ids []string
	for _, group := range placement.DeviceSelector {
		ids = append(ids, group.IDs...)
	}

	return ids
}
