package v1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBenchmarkPhaseIsTerminal(t *testing.T) {
	for phase, want := range map[BenchmarkPhase]bool{
		"": false, BenchmarkPhasePENDING: false, BenchmarkPhaseRUNNING: false, BenchmarkPhaseDELETED: false,
		BenchmarkPhaseSUCCEEDED: true, BenchmarkPhaseFAILED: true, BenchmarkPhaseCANCELLED: true,
	} {
		assert.Equal(t, want, phase.IsTerminal(), "phase %q", phase)
	}
}

func TestBenchmarkJSONRoundTrip(t *testing.T) {
	raw := `{
		"id": 3,
		"api_version": "v1",
		"kind": "Benchmark",
		"metadata": {"name": "qwen-0-1222", "workspace": "default"},
		"spec": {
			"endpoint": "qwen", "dataset": "fixed-1k-128", "level_timeout_seconds": 1800, "cancel": true,
			"levels": [{"concurrency": 1, "requests": 20}, {"concurrency": 8, "requests": 80}]
		},
		"status": {
			"phase": "Running", "job_id": 9,
			"target": {"cluster": "c", "model": "m", "model_version": "v1", "served_model": "m", "engine": "vllm", "engine_version": "v0.32.0",
				"engine_args": {"max_model_len": 8192}, "replicas": 1, "resources": {"gpu": "1"}},
			"dataset": {"id": 1, "name": "fixed-1k-128", "display_name": "", "source_type": "builtin", "content_sha256": "ab",
				"summary": {"requests": 2, "input_tokens": {"mean": 1.5, "p50": 1, "p90": 2, "max": 2},
					"output_tokens": {"mean": 1.5, "p50": 1, "p90": 2, "max": 2},
					"shared_prefix_ratio": null, "prefix_unknown_requests": 2, "excluded_requests": 0}},
			"levels": [
				{"concurrency": 1, "requests": 20, "state": "completed", "succeeded": 19, "failed": 1, "duration_seconds": 10.5,
					"output_tokens_per_second": 100, "requests_per_second": 2, "ttft_ms": {"mean": 1, "p50": 1, "p90": 2, "p99": 3},
					"tpot_ms": {"mean": 1, "p50": 1, "p90": 2, "p99": 3}, "input_tokens_mean": 1024, "output_tokens_mean": 128,
					"cache_hit_ratio": 0, "skipped_too_long": 0, "error": {"status": 500, "message": "boom", "count": 1}},
				{"concurrency": 8, "requests": 80, "state": "waiting", "succeeded": 0, "failed": 0, "duration_seconds": null,
					"output_tokens_per_second": null, "requests_per_second": null, "ttft_ms": null, "tpot_ms": null,
					"input_tokens_mean": null, "output_tokens_mean": null, "cache_hit_ratio": null, "skipped_too_long": 0, "error": null}
			]
		}
	}`

	var benchmark Benchmark
	require.NoError(t, json.Unmarshal([]byte(raw), &benchmark))

	out, err := json.Marshal(&benchmark)
	require.NoError(t, err)
	assert.JSONEq(t, raw, string(out))
}
