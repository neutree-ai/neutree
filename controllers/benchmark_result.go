package controllers

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	"k8s.io/klog/v2"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/auth"
	"github.com/neutree-ai/neutree/pkg/storage"
)

const (
	benchmarkResultFile = "result.json"

	maxLevelErrorChars = 300
	redacted           = "[redacted]"
)

// readResult copies the last result.json into the levels. An invalid file is
// ignored: the levels keep what was read before.
func (c *BenchmarkController) readResult(benchmark *v1.Benchmark, status *v1.BenchmarkStatus) (valid bool, err error) {
	if status.JobID == 0 {
		return false, nil
	}

	var rows []struct {
		Data json.RawMessage `json:"data_json"`
	}

	if err := c.storage.GenericQuery(storage.JOB_ARTIFACT_TABLE, "data_json", []storage.Filter{
		{Column: "job_id", Operator: "eq", Value: strconv.Itoa(status.JobID)},
		{Column: "name", Operator: "eq", Value: benchmarkResultFile},
	}, &rows); err != nil {
		return false, errors.Wrap(err, "failed to read "+benchmarkResultFile)
	}

	if len(rows) == 0 {
		return false, nil
	}

	data := rows[0].Data

	// The file comes from the job, which knows the key.
	if key, err := auth.BenchmarkGatewayKey(c.jwtSecret, benchmark.ID, status.JobID); err == nil {
		data = bytes.ReplaceAll(data, []byte(key), []byte(redacted))
	}

	levels, err := parseBenchmarkResult(data, benchmark.Spec.Levels)
	if err != nil {
		klog.Warningf("Benchmark %s: ignoring %s: %v", benchmark.Metadata.WorkspaceName(), benchmarkResultFile, err)
		return false, nil
	}

	status.Levels = levels

	if status.StartTime == "" && levels[0].State != v1.BenchmarkLevelWAITING {
		status.StartTime = FormatStatusTime()
	}

	return true, nil
}

func parseBenchmarkResult(data []byte, spec []v1.BenchmarkLevel) ([]v1.BenchmarkLevelStatus, error) {
	var levels []v1.BenchmarkLevelStatus
	if err := json.Unmarshal(data, &levels); err != nil {
		return nil, errors.New("it is not a list of levels")
	}

	if len(levels) == 0 || len(levels) != len(spec) {
		return nil, errors.Errorf("it has %d levels, not %d", len(levels), len(spec))
	}

	for i := range levels {
		level := &levels[i]

		if level.Concurrency != spec[i].Concurrency || spec[i].Requests == nil || level.Requests != *spec[i].Requests {
			return nil, errors.Errorf("level %d is not the level of the spec", i)
		}

		switch level.State {
		case v1.BenchmarkLevelWAITING, v1.BenchmarkLevelRUNNING, v1.BenchmarkLevelCOMPLETED,
			v1.BenchmarkLevelTIMEDOUT, v1.BenchmarkLevelFAILED, v1.BenchmarkLevelINCOMPLETE:
		default:
			return nil, errors.Errorf("level %d has an unknown state", i)
		}

		if level.Succeeded < 0 || level.Failed < 0 || level.Succeeded+level.Failed > level.Requests || level.SkippedTooLong < 0 {
			return nil, errors.Errorf("level %d has impossible counts", i)
		}

		if level.Error != nil {
			if message := []rune(level.Error.Message); len(message) > maxLevelErrorChars {
				level.Error.Message = string(message[:maxLevelErrorChars])
			}
		}
	}

	return levels, nil
}

// closeLevels marks what did not finish and stamps the end.
func closeLevels(status *v1.BenchmarkStatus) {
	levels := make([]v1.BenchmarkLevelStatus, len(status.Levels))
	copy(levels, status.Levels)

	for i := range levels {
		if levels[i].State == v1.BenchmarkLevelWAITING || levels[i].State == v1.BenchmarkLevelRUNNING {
			levels[i].State = v1.BenchmarkLevelINCOMPLETE
		}
	}

	if len(levels) > 0 {
		status.Levels = levels
	}

	status.CompletionTime = FormatStatusTime()
}

func waitingLevels(spec *v1.BenchmarkSpec) []v1.BenchmarkLevelStatus {
	levels := make([]v1.BenchmarkLevelStatus, len(spec.Levels))
	for i, level := range spec.Levels {
		levels[i] = v1.BenchmarkLevelStatus{Concurrency: level.Concurrency, State: v1.BenchmarkLevelWAITING}
		if level.Requests != nil { // the database fills in the default
			levels[i].Requests = *level.Requests
		}
	}

	return levels
}

func anySucceeded(levels []v1.BenchmarkLevelStatus) bool {
	for i := range levels {
		if levels[i].Succeeded > 0 {
			return true
		}
	}

	return false
}

// redact keeps the gateway key out of a message that quotes the job's output.
func (c *BenchmarkController) redact(benchmark *v1.Benchmark, jobID int, message string) string {
	key, err := auth.BenchmarkGatewayKey(c.jwtSecret, benchmark.ID, jobID)
	if err != nil {
		return message
	}

	return strings.ReplaceAll(message, key, redacted)
}
