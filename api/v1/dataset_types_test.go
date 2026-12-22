package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDatasetPhaseIsTerminal(t *testing.T) {
	for phase, want := range map[DatasetPhase]bool{
		"": false, DatasetPhasePENDING: false, DatasetPhaseBUILDING: false, DatasetPhaseDELETED: false,
		DatasetPhaseREADY: true, DatasetPhaseFAILED: true, DatasetPhaseCANCELLED: true,
	} {
		assert.Equal(t, want, phase.IsTerminal(), "phase %q", phase)
	}
}

func TestDatasetJSONRoundTrip(t *testing.T) {
	raw := `{
		"id": 3,
		"api_version": "v1",
		"kind": "Dataset",
		"metadata": {"name": "peak", "workspace": "default", "display_name": "Peak"},
		"spec": {
			"source_type": "access-log",
			"access_log": {"endpoint_type": "external-endpoint", "endpoint": "qwen", "api_key_id": "6f1c2d3e-0000-4000-8000-000000000001", "model": "qwen3", "start_time": "2026-12-20T01:00:00+00:00", "end_time": "2026-12-20T02:00:00+00:00", "max_requests": 1000},
			"cancel": true
		},
		"status": {
			"phase": "Ready", "job_id": 9, "content_sha256": "ab", "content_size": 12,
			"summary": {
				"requests": 2,
				"input_tokens": {"mean": 1.5, "p50": 1, "p90": 2, "max": 2},
				"output_tokens": {"mean": 1.5, "p50": 1, "p90": 2, "max": 2},
				"input_histogram": {"edges": [1, 2, 4], "counts": [1, 1]},
				"output_histogram": {"edges": [1, 2, 4], "counts": [1, 1]},
				"shared_prefix_ratio": null,
				"prefix_unknown_requests": 2,
				"excluded_requests": 0,
				"covered_start": "2026-12-20T01:00:00Z",
				"covered_end": "2026-12-20T01:30:00Z",
				"truncated": false
			}
		}
	}`

	var dataset Dataset
	require.NoError(t, json.Unmarshal([]byte(raw), &dataset))

	assert.Equal(t, "3", dataset.GetID())
	assert.Equal(t, "default", dataset.GetWorkspace())
	assert.Equal(t, 1000, *dataset.Spec.AccessLog.MaxRequests)

	out, err := json.Marshal(&dataset)
	require.NoError(t, err)
	assert.JSONEq(t, raw, string(out))
}
