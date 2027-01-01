package resource

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"

	"gopkg.in/yaml.v3"

	"github.com/neutree-ai/neutree/pkg/scheme"
)

// KindPriority defines the topological apply order.
// Lower values are applied first. For delete, reverse this order.
var KindPriority = map[string]int{
	"Workspace":        0,
	"Engine":           1,
	"IdentitySource":   1,
	"ImageRegistry":    1,
	"LogSink":          1,
	"AlertReceiver":    1,
	"ModelRegistry":    1,
	"Role":             1,
	"OEMConfig":        1,
	"Cluster":          2,
	"Endpoint":         3,
	"Job":              3,
	"ExternalEndpoint": 3,
	"ModelCatalog":     3,
	"RoleAssignment":   3,
}

// ParseMultiDocYAML splits a multi-document YAML file and decodes each document
// into the corresponding Go type via the scheme decoder.
func ParseMultiDocYAML(data []byte, decoder scheme.Decoder) ([]scheme.Object, error) {
	resources, _, err := ParseManifests(data, decoder)

	return resources, err
}

// NullSpecs is the set of decoded resources whose document says `spec: null`.
type NullSpecs map[scheme.Object]struct{}

// Has reports whether the document of obj says `spec: null`.
func (n NullSpecs) Has(obj scheme.Object) bool {
	_, ok := n[obj]
	return ok
}

// ParseManifests is ParseMultiDocYAML that also reports which documents carry
// an explicit null spec. The decoded types drop it, so a request built from
// them looks the same as one that omits spec.
func ParseManifests(data []byte, decoder scheme.Decoder) ([]scheme.Object, NullSpecs, error) {
	var resources []scheme.Object

	nullSpecs := NullSpecs{}

	yamlDecoder := yaml.NewDecoder(bytes.NewReader(data))

	for {
		var raw map[string]any
		if err := yamlDecoder.Decode(&raw); err != nil {
			if err == io.EOF {
				break
			}

			return nil, nil, fmt.Errorf("failed to decode YAML document: %w", err)
		}

		if len(raw) == 0 {
			continue
		}

		// Normalize legacy field names
		if v, ok := raw["apiVersion"]; ok {
			if _, exists := raw["api_version"]; !exists {
				raw["api_version"] = v
				delete(raw, "apiVersion")
			}
		}

		jsonData, err := json.Marshal(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to convert YAML to JSON: %w", err)
		}

		obj, err := decoder.Decode(jsonData, "")
		if err != nil {
			return nil, nil, fmt.Errorf("failed to decode resource: %w", err)
		}

		resources = append(resources, obj)

		// A Workspace has no spec, so a null one loses nothing.
		if spec, ok := raw["spec"]; ok && spec == nil && obj.GetKind() != "Workspace" {
			nullSpecs[obj] = struct{}{}
		}
	}

	return resources, nullSpecs, nil
}

// SortByPriority sorts resources by their dependency priority (stable sort).
func SortByPriority(resources []scheme.Object) {
	sort.SliceStable(resources, func(i, j int) bool {
		return PriorityOf(resources[i].GetKind()) < PriorityOf(resources[j].GetKind())
	})
}

// SortByReversePriority sorts resources in reverse dependency order (dependents first).
func SortByReversePriority(resources []scheme.Object) {
	sort.SliceStable(resources, func(i, j int) bool {
		return PriorityOf(resources[i].GetKind()) > PriorityOf(resources[j].GetKind())
	})
}

// PriorityOf returns the priority of a resource kind. Unknown kinds go last.
func PriorityOf(kind string) int {
	if p, ok := KindPriority[kind]; ok {
		return p
	}

	return 99
}

// Label builds a display label like "Kind/workspace/name" or "Kind/name".
func Label(kind, workspace, name string) string {
	if workspace != "" {
		return kind + "/" + workspace + "/" + name
	}

	return kind + "/" + name
}
