// Package dataset reads the content of datasets.
package dataset

import (
	"bufio"
	"encoding/json"
	"io"

	"github.com/klauspost/compress/zstd"
	"github.com/pkg/errors"
)

const (
	// maxExpandedBytes is the largest content llm-bench writes. The limit also
	// keeps a crafted file from expanding without end.
	maxExpandedBytes = 128 << 20
	// maxWindowBytes fits the long window (window_log 27) llm-bench compresses
	// with to deduplicate shared prefixes.
	maxWindowBytes = 128 << 20
)

// Request is one line of a dataset content file: a zstd-compressed JSONL.
type Request struct {
	Text         string `json:"text"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
	// SharedPrefixTokens is nil when the prefix is unknown.
	SharedPrefixTokens *int `json:"shared_prefix_tokens"`
	// TimestampMs is relative to the first request, nil when there is none.
	TimestampMs *int64 `json:"timestamp_ms"`
}

// ReadRequests returns up to limit requests from offset on. It decompresses
// only as far as the last one it returns.
func ReadRequests(content io.Reader, offset, limit int) ([]Request, error) {
	return readRequests(content, offset, limit, maxExpandedBytes)
}

func readRequests(content io.Reader, offset, limit int, maxExpanded int64) ([]Request, error) {
	requests := []Request{}
	if limit <= 0 {
		return requests, nil
	}

	decoder, err := zstd.NewReader(content, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true),
		zstd.WithDecoderMaxWindow(maxWindowBytes))
	if err != nil {
		return nil, errors.Wrap(err, "failed to open the dataset content")
	}
	defer decoder.Close()

	// One byte over the limit tells content that is cut from content that fits.
	expanded := &io.LimitedReader{R: decoder, N: maxExpanded + 1}
	scanner := bufio.NewScanner(expanded)
	scanner.Buffer(make([]byte, 0, 64<<10), maxExpandedBytes+1)

	for index := 0; len(requests) < limit && scanner.Scan(); index++ {
		if expanded.N <= 0 {
			break
		}

		if index < offset {
			continue
		}

		var request Request
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			return nil, errors.Wrapf(err, "invalid dataset request %d", index)
		}

		requests = append(requests, request)
	}

	if expanded.N <= 0 {
		return nil, errors.Errorf("the dataset content expands to more than %d bytes", maxExpanded)
	}

	if err := scanner.Err(); err != nil {
		return nil, errors.Wrap(err, "failed to read the dataset content")
	}

	return requests, nil
}
