package resourceparser

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseDeviceAnnotationsUsesReportedUUID(t *testing.T) {
	devices, err := ParseDeviceAnnotations(map[string]string{
		NeutreeAcceleratorDevicesAnnotation: `[{"id":"0","uuid":" GPU-a "},{"id":" GPU-b "}]`,
	})
	require.NoError(t, err)
	require.Len(t, devices, 2)
	require.Equal(t, "GPU-a", devices[0].UUID)
	require.Equal(t, "GPU-b", devices[1].UUID)
}

func TestParseDeviceAnnotationsRejectsInvalidInventories(t *testing.T) {
	for _, test := range []struct{ name, value, failure string }{
		{"invalid JSON", "{", "failed to parse"},
		{"missing identity", `[{"uuid":"GPU-a"},{"id":" "}]`, "missing device identity at index 1"},
		{"duplicate identity", `[{"uuid":"GPU-a"},{"id":" GPU-a "}]`, "duplicate device identity GPU-a"},
	} {
		t.Run(test.name, func(t *testing.T) {
			devices, err := ParseDeviceAnnotations(map[string]string{
				NeutreeAcceleratorDevicesAnnotation: test.value,
			})
			require.ErrorContains(t, err, test.failure)
			require.Empty(t, devices)
		})
	}
}
