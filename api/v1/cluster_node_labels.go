package v1

import (
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

func ValidManagedNodeLabel(key, value string) bool {
	switch key {
	case "neutree.ai/nvidia-vgpu-enabled", "neutree.ai/ascend-vnpu-enabled", "neutree.ai/ascend-card-type":
		return false
	}

	return strings.HasPrefix(key, "neutree.ai/") && len(validation.IsQualifiedName(key)) == 0 && len(validation.IsValidLabelValue(value)) == 0
}
