package export

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/pkg/client"
	"github.com/neutree-ai/neutree/pkg/tracecsv"
)

func intPtr(n int) *int { return &n }

func TestJSONLWriter(t *testing.T) {
	var buf bytes.Buffer

	w, err := newTraceWriter("jsonl", &buf)
	require.NoError(t, err)
	require.NoError(t, w.Write(client.AITrace{RequestID: "a"}))
	require.NoError(t, w.Write(client.AITrace{RequestID: "b"}))
	require.NoError(t, w.Close())

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 2)

	var rec client.AITrace
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &rec))
	require.Equal(t, "b", rec.RequestID)
}

func TestJSONArrayWriterEmitsValidArray(t *testing.T) {
	var buf bytes.Buffer

	w, err := newTraceWriter("json", &buf)
	require.NoError(t, err)
	require.NoError(t, w.Write(client.AITrace{RequestID: "a"}))
	require.NoError(t, w.Write(client.AITrace{RequestID: "b"}))
	require.NoError(t, w.Close())

	var recs []client.AITrace
	require.NoError(t, json.Unmarshal(buf.Bytes(), &recs))
	require.Len(t, recs, 2)
}

func TestJSONArrayWriterEmptyIsValid(t *testing.T) {
	var buf bytes.Buffer

	w, err := newTraceWriter("json", &buf)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	var recs []client.AITrace
	require.NoError(t, json.Unmarshal(buf.Bytes(), &recs))
	require.Empty(t, recs)
}

func TestCSVWriterHeaderAndPointerColumns(t *testing.T) {
	var buf bytes.Buffer

	w, err := newTraceWriter("csv", &buf)
	require.NoError(t, err)
	require.NoError(t, w.Write(client.AITrace{
		RequestID:      "a",
		ResponseStatus: 200,
		TotalTokens:    intPtr(42),
		// PromptTokens left nil -> empty column
	}))
	require.NoError(t, w.Close())

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 2)
	require.Equal(t, strings.Join(tracecsv.Header, ","), lines[0])
	require.Contains(t, lines[1], "a,")
	require.Contains(t, lines[1], ",42,") // total_tokens rendered
}

func TestUnsupportedFormat(t *testing.T) {
	_, err := newTraceWriter("xml", &bytes.Buffer{})
	require.Error(t, err)
}

func i64Ptr(n int64) *int64 { return &n }

func TestUsageCSVWriterHeaderAndNullColumns(t *testing.T) {
	var buf bytes.Buffer

	w, err := newUsageWriter("csv", &buf)
	require.NoError(t, err)
	require.NoError(t, w.Write(client.UsageRow{
		Date:       "2026-07-15",
		APIKeyName: "my-key",
		Usage:      i64Ptr(42),
		// token and cost columns left nil -> empty columns
	}))
	require.NoError(t, w.Close())

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 2)
	require.Equal(t, strings.Join(usageCSVHeader, ","), lines[0])
	require.Contains(t, lines[1], "my-key")
	require.True(t, strings.HasSuffix(lines[1], ",42,,,,,,")) // usage=42, token and cost columns empty
}

func TestUsageCSVWriterBreakdownColumns(t *testing.T) {
	var buf bytes.Buffer

	cost := 0.0125

	w, err := newUsageWriter("csv", &buf)
	require.NoError(t, err)
	require.NoError(t, w.Write(client.UsageRow{
		Date:                "2026-07-15",
		Usage:               i64Ptr(30),
		PromptTokens:        i64Ptr(10),
		CompletionTokens:    i64Ptr(20),
		CacheReadTokens:     i64Ptr(4),
		CacheCreationTokens: i64Ptr(2),
		ReasoningTokens:     i64Ptr(5),
		CostUSD:             &cost,
	}))
	require.NoError(t, w.Close())

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 2)
	require.True(t, strings.HasSuffix(lines[1], ",30,10,20,4,2,5,0.0125"), lines[1])
}

func TestUsageJSONWriterEmitsValidArray(t *testing.T) {
	var buf bytes.Buffer

	w, err := newUsageWriter("json", &buf)
	require.NoError(t, err)
	require.NoError(t, w.Write(client.UsageRow{APIKeyID: "a"}))
	require.NoError(t, w.Write(client.UsageRow{APIKeyID: "b"}))
	require.NoError(t, w.Close())

	var recs []client.UsageRow
	require.NoError(t, json.Unmarshal(buf.Bytes(), &recs))
	require.Len(t, recs, 2)
}

func TestUsageUnsupportedFormat(t *testing.T) {
	_, err := newUsageWriter("xml", &bytes.Buffer{})
	require.Error(t, err)
}

func TestCSVDestination(t *testing.T) {
	var buf bytes.Buffer
	cached := 8
	estTotal := 55
	w, err := newTraceWriter("csv", &buf)
	require.NoError(t, err)
	require.NoError(t, w.Write(client.AITrace{
		RequestID:            "a",
		Upstream:             "provider",
		UpstreamModel:        "model",
		CacheReadTokens:      &cached,
		StreamState:          "downstream_interrupted",
		TerminationSignal:    "downstream_cancelled",
		UsageSource:          "gateway_estimate",
		EstimatedTotalTokens: &estTotal,
		MessageID:            "gen-1",
		ProviderRequestID:    "prov-1",
	}))
	require.NoError(t, w.Close())
	rows, err := csv.NewReader(&buf).ReadAll()
	require.NoError(t, err)
	for i, column := range rows[0] {
		switch column {
		case "upstream":
			require.Equal(t, "provider", rows[1][i])
		case "upstream_model":
			require.Equal(t, "model", rows[1][i])
		case "cache_read_tokens":
			require.Equal(t, "8", rows[1][i])
		case "cache_creation_tokens":
			require.Empty(t, rows[1][i])
		case "stream_state":
			require.Equal(t, "downstream_interrupted", rows[1][i])
		case "termination_signal":
			require.Equal(t, "downstream_cancelled", rows[1][i])
		case "usage_source":
			require.Equal(t, "gateway_estimate", rows[1][i])
		case "estimated_total_tokens":
			require.Equal(t, "55", rows[1][i])
		case "message_id":
			require.Equal(t, "gen-1", rows[1][i])
		case "provider_request_id":
			require.Equal(t, "prov-1", rows[1][i])
		}
	}
	require.Contains(t, rows[0], "stream_state")
	require.Contains(t, rows[0], "estimated_total_tokens")
	require.Contains(t, rows[0], "provider_request_id")
}
