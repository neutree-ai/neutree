package dataset

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ptr[T any](v T) *T { return &v }

// testdata/llm-bench.jsonl.zst was written by llm_bench.content.write_content.
func TestReadRequestsWrittenByLLMBench(t *testing.T) {
	want := []Request{
		{Text: "plain", InputTokens: 1, OutputTokens: 2, SharedPrefixTokens: ptr(0), TimestampMs: ptr(int64(0))},
		{Text: "换行\n\"引号\" \\ \t\r\u2028 emoji 👩‍💻", InputTokens: 1024, OutputTokens: 128},
		{Text: strings.Repeat("shared prefix ", 1000) + "tail", InputTokens: 3000, OutputTokens: 1, SharedPrefixTokens: ptr(512), TimestampMs: ptr(int64(1500))},
		{Text: "", InputTokens: 1, OutputTokens: 1, SharedPrefixTokens: ptr(0), TimestampMs: ptr(int64(86400000))},
	}

	data, err := os.ReadFile("testdata/llm-bench.jsonl.zst")
	require.NoError(t, err)

	for _, tt := range []struct {
		name          string
		offset, limit int
		want          []Request
	}{
		{"all", 0, 100, want},
		{"first", 0, 1, want[:1]},
		{"middle", 1, 2, want[1:3]},
		{"past the end", 4, 10, []Request{}},
		{"no limit", 0, 0, []Request{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadRequests(bytes.NewReader(data), tt.offset, tt.limit)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func compress(t *testing.T, data []byte, opts ...zstd.EOption) []byte {
	t.Helper()

	var buf bytes.Buffer

	w, err := zstd.NewWriter(&buf, opts...)
	require.NoError(t, err)
	_, err = w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	return buf.Bytes()
}

func TestReadRequestsLimits(t *testing.T) {
	line := `{"text":"` + strings.Repeat("a", 1000) + `","input_tokens":1,"output_tokens":1}` + "\n"
	data := compress(t, []byte(strings.Repeat(line, 100)))

	size := int64(100 * len(line))

	got, err := readRequests(bytes.NewReader(data), 99, 1, size)
	require.NoError(t, err)
	assert.Len(t, got, 1)

	_, err = readRequests(bytes.NewReader(data), 99, 1, size-1)
	assert.ErrorContains(t, err, "expands to more than")

	// A bomb: one endless line.
	bomb := compress(t, bytes.Repeat([]byte("a"), maxExpandedBytes+1))
	_, err = ReadRequests(bytes.NewReader(bomb), 0, 1)
	assert.ErrorContains(t, err, "expands to more than")

	_, err = ReadRequests(strings.NewReader("not zstd"), 0, 1)
	assert.Error(t, err)

	_, err = ReadRequests(bytes.NewReader(compress(t, []byte("not json\n"))), 0, 1)
	assert.ErrorContains(t, err, "invalid dataset request 0")
}

// A 128 MiB window is what llm-bench writes for large contents.
func TestReadRequestsLongWindow(t *testing.T) {
	line := `{"text":"x","input_tokens":1,"output_tokens":1}` + "\n"
	padding := `{"text":"` + strings.Repeat("b", 9<<20) + `","input_tokens":2,"output_tokens":1}` + "\n"
	data := compress(t, []byte(strings.Repeat(line+padding, 10)), zstd.WithWindowSize(maxWindowBytes))

	got, err := ReadRequests(bytes.NewReader(data), 19, 1)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 2, got[0].InputTokens)
}

func TestReadRequestsStopsEarly(t *testing.T) {
	var data strings.Builder
	for i := range 20000 {
		// Text zstd cannot compress away.
		data.WriteString(`{"text":"` + strings.Repeat(string(rune('a'+i%26))+string(rune('A'+i%7)), i%97) + `","input_tokens":1,"output_tokens":1}` + "\n")
	}

	compressed := compress(t, []byte(data.String()), zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithWindowSize(128<<10))
	counted := &countingReader{r: bytes.NewReader(compressed)}

	_, err := ReadRequests(counted, 0, 20)
	require.NoError(t, err)
	assert.Less(t, counted.n, len(compressed)/2)
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n

	return n, err
}
