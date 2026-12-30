package logs

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/util"
)

// fakeVL is a minimal VictoriaLogs stand-in: it records every LogsQL query it
// receives and answers each with the next canned NDJSON response.
type fakeVL struct {
	queries   []string
	responses []string
}

func (f *fakeVL) server(t *testing.T) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.queries = append(f.queries, r.URL.Query().Get("query"))
		w.Header().Set("Content-Type", "application/x-ndjson")

		if len(f.responses) > 0 {
			_, _ = w.Write([]byte(f.responses[0]))
			f.responses = f.responses[1:]
		}
	}))
}

func newTestStore(serverURL string) *traceStore {
	return newTraceStore(&Dependencies{
		AITraceStoreURL: serverURL,
		HTTPClient:      &util.DefaultHTTPClient{},
	})
}

// chunkLine renders one chunk record the way VictoriaLogs returns it (all
// values as strings); data is base64-encoded here for test readability.
func chunkLine(requestID, kind string, seq int, rawData string) string {
	rec := map[string]string{
		"request_id": requestID,
		"chunk_kind": kind,
		"chunk_seq":  fmt.Sprintf("%d", seq),
		"chunk_data": base64.StdEncoding.EncodeToString([]byte(rawData)),
	}
	b, _ := json.Marshal(rec)

	return string(b) + "\n"
}

func TestBaseQuery_ExcludesChunkRecords(t *testing.T) {
	// Every query the store issues must filter out chunk records; forgetting
	// this on any path would leak storage internals into lists and stats.
	fake := &fakeVL{responses: []string{"", "", "", "", "", "", ""}}
	server := fake.server(t)

	defer server.Close()

	store := newTestStore(server.URL)

	_, err := store.List(`workspace:="ws1"`, traceFilters{}, 10, false, timeWindow{})
	require.NoError(t, err)

	_, err = store.Get(`workspace:="ws1"`, "req-1")
	require.NoError(t, err)

	_, err = store.DayCounts(`workspace:="ws1"`, timeMustParse(t, "2026-07-01T00:00:00Z"), timeMustParse(t, "2026-07-02T00:00:00Z"))
	require.NoError(t, err)

	_, err = store.KeyStats(`workspace:="ws1"`, timeMustParse(t, "2026-07-01T00:00:00Z"))
	require.NoError(t, err)

	_, err = store.FilterOptions(`workspace:="ws1"`, traceFilters{}, timeWindow{}, 10)
	require.NoError(t, err)

	require.Len(t, fake.queries, 7)

	for i, q := range fake.queries {
		assert.Containsf(t, q, `NOT record_type:*`, "query %d: %s", i, q)
	}
}

func TestFilterOptions_MergesAndSorts(t *testing.T) {
	// Endpoints keep their type (names can collide across types); models are the
	// union of request_model and response_model, deduplicated and sorted.
	fake := &fakeVL{responses: []string{
		`{"endpoint_type":"external-endpoint","endpoint_name":"chat"}` + "\n" +
			`{"endpoint_type":"endpoint","endpoint_name":"chat"}` + "\n" +
			`{"endpoint_type":"endpoint","endpoint_name":"alpha"}` + "\n",
		`{"request_model":"qwen"}` + "\n" + `{"request_model":"gpt-x"}` + "\n",
		`{"response_model":"qwen"}` + "\n" + `{"response_model":"qwen-2"}` + "\n",
	}}
	server := fake.server(t)

	defer server.Close()

	store := newTestStore(server.URL)

	opts, err := store.FilterOptions(`workspace:="ws1"`, traceFilters{EndpointType: "endpoint"}, timeWindow{}, 10)
	require.NoError(t, err)

	assert.Equal(t, []AITraceEndpointOption{
		{Name: "alpha", Type: "endpoint"},
		{Name: "chat", Type: "endpoint"},
		{Name: "chat", Type: "external-endpoint"},
	}, opts.Endpoints)
	assert.Equal(t, []string{"gpt-x", "qwen", "qwen-2"}, opts.Models)
	assert.False(t, opts.EndpointsTruncated)
	assert.False(t, opts.ModelsTruncated)

	require.Len(t, fake.queries, 3)

	for _, q := range fake.queries {
		assert.Contains(t, q, `endpoint_type:="endpoint"`)
	}

	assert.Contains(t, fake.queries[0], `endpoint_name:* | uniq by (endpoint_type, endpoint_name) limit 11`)
	assert.Contains(t, fake.queries[1], `request_model:* | uniq by (request_model) limit 11`)
	assert.Contains(t, fake.queries[2], `response_model:* | uniq by (response_model) limit 11`)
}

func TestFilterOptions_Truncates(t *testing.T) {
	rows := func(field string, values ...string) string {
		var b strings.Builder
		for _, v := range values {
			line, _ := json.Marshal(map[string]string{field: v})
			b.Write(line)
			b.WriteString("\n")
		}

		return b.String()
	}

	cases := []struct {
		name           string
		requestModels  []string
		responseModels []string
		wantModels     []string
		wantTruncated  bool
	}{
		{
			name:          "union within limit",
			requestModels: []string{"a"}, responseModels: []string{"b"},
			wantModels: []string{"a", "b"},
		},
		{
			name:          "one field over limit",
			requestModels: []string{"c", "a", "b"},
			wantModels:    []string{"a", "b"}, wantTruncated: true,
		},
		{
			name:          "union over limit",
			requestModels: []string{"a", "b"}, responseModels: []string{"c", "d"},
			wantModels: []string{"a", "b"}, wantTruncated: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeVL{responses: []string{
				rows("endpoint_name", "e3", "e1", "e2"),
				rows("request_model", tc.requestModels...),
				rows("response_model", tc.responseModels...),
			}}
			server := fake.server(t)

			defer server.Close()

			opts, err := newTestStore(server.URL).FilterOptions(`workspace:="ws1"`, traceFilters{}, timeWindow{}, 2)
			require.NoError(t, err)

			require.Len(t, opts.Endpoints, 2)
			assert.Equal(t, "e1", opts.Endpoints[0].Name)
			assert.True(t, opts.EndpointsTruncated)
			assert.Equal(t, tc.wantModels, opts.Models)
			assert.Equal(t, tc.wantTruncated, opts.ModelsTruncated)
		})
	}
}

func TestGet_ReassemblesChunkedBodies(t *testing.T) {
	// A chunked trace is returned with whole bodies, reassembled from its
	// chunk records — out-of-order chunk rows must not corrupt the result.
	parent := `{"request_id":"req-1","workspace":"ws1","body_chunked":"true",` +
		`"request_chunks":"2","response_chunks":"1","response_status":"200"}` + "\n"
	chunks := chunkLine("req-1", "response", 0, `{"answer":42}`) +
		chunkLine("req-1", "request", 1, `world`) + // out of order on purpose
		chunkLine("req-1", "request", 0, `hello `)

	fake := &fakeVL{responses: []string{parent, chunks}}
	server := fake.server(t)

	defer server.Close()

	store := newTestStore(server.URL)

	item, err := store.Get(`workspace:="ws1"`, "req-1")
	require.NoError(t, err)
	require.NotNil(t, item)

	assert.Equal(t, "hello world", item.RequestBody)
	assert.Equal(t, `{"answer":42}`, item.ResponseBody)
	assert.False(t, item.BodyIncomplete)
	assert.False(t, item.BodyTruncated)

	// The chunk fetch is scoped like any trace query but must NOT carry the
	// chunk exclusion — it selects exactly the excluded records.
	require.Len(t, fake.queries, 2)
	assert.Contains(t, fake.queries[1], `record_type:="chunk"`)
	assert.Contains(t, fake.queries[1], `request_id:in("req-1")`)
	assert.NotContains(t, fake.queries[1], "NOT record_type")
	assert.Contains(t, fake.queries[1], `workspace:="ws1"`, "chunk fetch must stay permission-scoped")
}

func TestGet_MissingChunkMarksIncomplete(t *testing.T) {
	// Chunk records have no transactional tie to the parent: a lost chunk
	// degrades the body to its longest decodable prefix instead of failing.
	parent := `{"request_id":"req-1","workspace":"ws1","body_chunked":"true",` +
		`"request_chunks":"3","response_chunks":"0","response_status":"200"}` + "\n"
	chunks := chunkLine("req-1", "request", 0, "part0.") +
		chunkLine("req-1", "request", 2, "part2.") // seq 1 lost

	fake := &fakeVL{responses: []string{parent, chunks}}
	server := fake.server(t)

	defer server.Close()

	store := newTestStore(server.URL)

	item, err := store.Get(`workspace:="ws1"`, "req-1")
	require.NoError(t, err)
	require.NotNil(t, item)

	// Only the contiguous prefix survives; splicing part0+part2 would forge a
	// body that never existed.
	assert.Equal(t, "part0.", item.RequestBody)
	assert.True(t, item.BodyIncomplete)
}

func TestGet_LegacyRecordUnchanged(t *testing.T) {
	// Pre-chunking records carry no chunk metadata: no second query is made
	// and the inline bodies pass through untouched.
	parent := `{"request_id":"req-1","workspace":"ws1","response_status":"200",` +
		`"request_body":"{\"q\":1}","response_body":"{\"a\":2}"}` + "\n"

	fake := &fakeVL{responses: []string{parent}}
	server := fake.server(t)

	defer server.Close()

	store := newTestStore(server.URL)

	item, err := store.Get(`workspace:="ws1"`, "req-1")
	require.NoError(t, err)
	require.NotNil(t, item)

	assert.Equal(t, `{"q":1}`, item.RequestBody)
	assert.Equal(t, `{"a":2}`, item.ResponseBody)
	assert.False(t, item.BodyIncomplete)
	require.Len(t, fake.queries, 1, "no chunk fetch for a legacy record")
}

func TestList_IncludeBodyReassemblesInOneBatch(t *testing.T) {
	// A body-carrying page reassembles every chunked record on it with a
	// single batched chunk query; plain records are untouched.
	page := `{"request_id":"req-a","workspace":"ws1","body_chunked":"true",` +
		`"request_chunks":"1","response_chunks":"1","response_status":"200"}` + "\n" +
		`{"request_id":"req-b","workspace":"ws1","response_status":"200",` +
		`"request_body":"inline-req","response_body":"inline-resp"}` + "\n" +
		`{"request_id":"req-c","workspace":"ws1","body_chunked":"true",` +
		`"request_chunks":"1","response_chunks":"0","response_status":"500","body_truncated":"true"}` + "\n"
	chunks := chunkLine("req-a", "request", 0, "a-req") +
		chunkLine("req-a", "response", 0, "a-resp") +
		chunkLine("req-c", "request", 0, "c-req")

	fake := &fakeVL{responses: []string{page, chunks}}
	server := fake.server(t)

	defer server.Close()

	store := newTestStore(server.URL)

	items, err := store.List(`workspace:="ws1"`, traceFilters{}, 50, true, timeWindow{})
	require.NoError(t, err)
	require.Len(t, items, 3)

	assert.Equal(t, "a-req", items[0].RequestBody)
	assert.Equal(t, "a-resp", items[0].ResponseBody)
	assert.Equal(t, "inline-req", items[1].RequestBody)
	assert.Equal(t, "c-req", items[2].RequestBody)
	assert.Empty(t, items[2].ResponseBody)
	assert.True(t, items[2].BodyTruncated)
	assert.False(t, items[2].BodyIncomplete)

	require.Len(t, fake.queries, 2, "all chunked records share one chunk fetch")
	assert.Contains(t, fake.queries[1], `request_id:in("req-a","req-c")`)
	// The fetch limit is inferred from the parents' chunk counts (1+1 and
	// 1+0), not from any constant mirroring Vector's max_chunks.
	assert.Contains(t, fake.queries[1], "| limit 3")
	// Body-mode list queries must project the chunk metadata columns.
	assert.Contains(t, fake.queries[0], "body_chunked")
}

func TestList_WithoutBodySkipsChunkFetch(t *testing.T) {
	// Metadata-only pages never trigger chunk fetches, even when the page
	// contains chunked records (their chunk metadata is not even projected) —
	// but the body_truncated flag IS projected, so truncated traces stay
	// recognizable in the list view.
	page := `{"request_id":"req-a","workspace":"ws1","response_status":"200","body_truncated":"true"}` + "\n"

	fake := &fakeVL{responses: []string{page}}
	server := fake.server(t)

	defer server.Close()

	store := newTestStore(server.URL)

	items, err := store.List(`workspace:="ws1"`, traceFilters{}, 50, false, timeWindow{})
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.True(t, items[0].BodyTruncated)
	require.Len(t, fake.queries, 1)
	assert.NotContains(t, fake.queries[0], "body_chunked")
	assert.Contains(t, fake.queries[0], "body_truncated")
}

func TestAssembleBody(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

	cases := []struct {
		name  string
		parts []traceChunk
		want  int
		body  string
		ok    bool
	}{
		{"empty complete", nil, 0, "", true},
		{"single", []traceChunk{{seq: 0, data: b64("abc")}}, 1, "abc", true},
		{"out of order", []traceChunk{{seq: 1, data: b64("def")}, {seq: 0, data: b64("abc")}}, 2, "abcdef", true},
		{"missing head", []traceChunk{{seq: 1, data: b64("def")}}, 2, "", false},
		{"missing middle keeps prefix", []traceChunk{{seq: 0, data: b64("abc")}, {seq: 2, data: b64("ghi")}}, 3, "abc", false},
		{"duplicate seq", []traceChunk{{seq: 0, data: b64("abc")}, {seq: 0, data: b64("abc")}}, 2, "abc", false},
		{"undecodable", []traceChunk{{seq: 0, data: "!!!not-base64!!!"}}, 1, "", false},
		// A corrupt later chunk degrades to the longest decodable prefix
		// rather than wiping out the valid chunks before it.
		{"corrupt tail keeps prefix", []traceChunk{{seq: 0, data: b64("abc")}, {seq: 1, data: "###"}}, 2, "abc", false},
		// Stray rows must not resurrect a body the parent recorded as empty.
		{"stray parts with want zero", []traceChunk{{seq: 0, data: b64("ghost")}}, 0, "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, ok := assembleBody(tc.parts, tc.want)
			assert.Equal(t, tc.body, body)
			assert.Equal(t, tc.ok, ok)
		})
	}
}

func TestVectorContract_ChunkedRoundTrip(t *testing.T) {
	// End-to-end shape check against the exact record layout Vector's
	// prepare_trace_payload emits for an oversized CJK body (verified against
	// vector 0.47.0): base64 chunk_data, integer-string chunk_seq, parent
	// counts. Byte-exactness across a chunk boundary is the property that
	// motivated base64 (raw chunks() splits multi-byte characters).
	body := strings.Repeat("访问日志超大请求体测试", 3) // multi-byte content
	encoded := base64.StdEncoding.EncodeToString([]byte(body))
	half := (len(encoded) / 2 / 4) * 4 // split on a 4-char base64 boundary mid-character

	parent := `{"request_id":"req-1","workspace":"ws1","body_chunked":"true",` +
		`"request_chunks":"2","response_chunks":"0","response_status":"200"}` + "\n"
	chunks := `{"request_id":"req-1","chunk_kind":"request","chunk_seq":"0","chunk_data":"` + encoded[:half] + `"}` + "\n" +
		`{"request_id":"req-1","chunk_kind":"request","chunk_seq":"1","chunk_data":"` + encoded[half:] + `"}` + "\n"

	fake := &fakeVL{responses: []string{parent, chunks}}
	server := fake.server(t)

	defer server.Close()

	store := newTestStore(server.URL)

	item, err := store.Get(`workspace:="ws1"`, "req-1")
	require.NoError(t, err)
	require.NotNil(t, item)
	assert.Equal(t, body, item.RequestBody)
	assert.False(t, item.BodyIncomplete)
}

func timeMustParse(t *testing.T, s string) time.Time {
	t.Helper()

	parsed, err := time.Parse(time.RFC3339, s)
	require.NoError(t, err)

	return parsed
}

func TestDestinationAndScopedRequestIDFilter(t *testing.T) {
	record, err := json.Marshal(map[string]string{"request_id": "r", "request_model": "client-model", "response_status": "502", "upstream": "b", "upstream_model": "m2"})
	require.NoError(t, err)
	fake := &fakeVL{responses: []string{string(record)}}
	server := fake.server(t)
	defer server.Close()
	rows, err := newTestStore(server.URL).List(`workspace:="ws" endpoint_type:="external-endpoint"`, traceFilters{RequestID: `a" OR *`, RequestModel: "client-model", Upstream: "b", UpstreamModel: "m2"}, 10, true, timeWindow{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "client-model", rows[0].RequestModel)
	require.Equal(t, 502, rows[0].ResponseStatus)
	require.Equal(t, "b", rows[0].Upstream)
	require.Equal(t, "m2", rows[0].UpstreamModel)
	require.Contains(t, fake.queries[0], `workspace:="ws" endpoint_type:="external-endpoint"`)
	require.Contains(t, fake.queries[0], `request_id:="a\" OR *"`)
	require.Contains(t, fake.queries[0], `upstream:="b"`)
	require.Contains(t, fake.queries[0], `upstream_model:="m2"`)
}

func TestDestinationCompatibility(t *testing.T) {
	old, ok := decodeVLRecord([]byte(`{"request_id":"old","response_status":"200"}`))
	require.True(t, ok)
	require.Empty(t, old.Upstream)
	require.Empty(t, old.UpstreamModel)
	require.Empty(t, old.StreamState)
	require.Empty(t, old.UsageSource)
	require.Nil(t, old.EstimatedTotalTokens)
	previous, ok := decodeVLRecord([]byte(`{"request_id":"previous","upstream":"provider","upstream_model":"model","routing":"broken"}`))
	require.True(t, ok)
	require.Equal(t, "provider", previous.Upstream)
	require.Equal(t, "model", previous.UpstreamModel)
}

func TestInterruptedStreamDecodeFilterAndKeyStats(t *testing.T) {
	rec, ok := decodeVLRecord([]byte(`{
		"request_id":"req-int","response_status":"200","stream":"true",
		"stream_state":"downstream_interrupted","termination_signal":"downstream_cancelled",
		"usage_source":"gateway_estimate","estimated_prompt_tokens":"12","estimated_completion_tokens":"34","estimated_total_tokens":"46",
		"message_id":"gen-abc","provider_request_id":"prov-xyz"
	}`))
	require.True(t, ok)
	assert.Equal(t, "downstream_interrupted", rec.StreamState)
	assert.Equal(t, "downstream_cancelled", rec.TerminationSignal)
	assert.Equal(t, "gateway_estimate", rec.UsageSource)
	assert.Nil(t, rec.TotalTokens)
	require.NotNil(t, rec.EstimatedPromptTokens)
	require.NotNil(t, rec.EstimatedCompletionTokens)
	require.NotNil(t, rec.EstimatedTotalTokens)
	assert.Equal(t, 12, *rec.EstimatedPromptTokens)
	assert.Equal(t, 34, *rec.EstimatedCompletionTokens)
	assert.Equal(t, 46, *rec.EstimatedTotalTokens)
	assert.Equal(t, "gen-abc", rec.MessageID)
	assert.Equal(t, "prov-xyz", rec.ProviderRequestID)

	fake := &fakeVL{responses: []string{
		"",
		`{"api_key_id":"k1","requests":"4","tokens":"1000","partial_prompt":"5000","partial_completion":"25","avg_duration_ms":"120.5","success":"2"}` + "\n",
	}}
	server := fake.server(t)
	defer server.Close()

	store := newTestStore(server.URL)
	_, err := store.List(`workspace:="ws1"`, traceFilters{StreamState: "downstream_interrupted"}, 10, false, timeWindow{})
	require.NoError(t, err)
	assert.Contains(t, fake.queries[0], `stream_state:="downstream_interrupted"`)
	assert.Contains(t, fake.queries[0], "estimated_total_tokens")
	assert.Contains(t, fake.queries[0], "provider_request_id")

	stats, err := store.KeyStats(`workspace:="ws1"`, timeMustParse(t, "2026-07-01T00:00:00Z"))
	require.NoError(t, err)
	assert.Contains(t, fake.queries[1], `count() if ((response_status:~"^[23]") (stream_state:="completed" OR stream_state:="" OR NOT stream_state:*)) success`)
	assert.Contains(t, fake.queries[1], `sum(total_tokens) if (NOT usage_source:="provider_partial") tokens`)
	assert.Contains(t, fake.queries[1], `sum(prompt_tokens) if (usage_source:="provider_partial") partial_prompt`)
	require.Len(t, stats, 1)
	assert.Equal(t, int64(6025), stats[0].Tokens)
	assert.Equal(t, int64(2), stats[0].Success)
}
