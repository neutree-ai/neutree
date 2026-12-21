package builtin_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/dataset"
	"github.com/neutree-ai/neutree/internal/dataset/builtin"
	"github.com/neutree-ai/neutree/internal/dataset/builtin/content"
)

// A released dataset is never changed or removed: comparing two benchmark runs
// relies on it. For new content add an entry with a new name; do not edit one.
var released = map[string]string{
	"fixed-1k-128":   "bf05cd6457a391815b55de11673db00889f0a7d96b5fea034e0f8f41604fb769",
	"fixed-1k-1k":    "4c4ad498e958354421ca765db6f9aa8af3cd8e7a3cc41160151a44d70fba21dd",
	"fixed-8k-1k":    "50670c5492d56f85edf848d23156f17c3307b733ae74a4fcad224899534af569",
	"sharegpt":       "fb1492182f43515c82eb0077d07b96a63168ddac34024d5447a7f9cf21019d5d",
	"agent-toolcall": "8cb3bf96b7d927ee9d290f910774607e252540685bea2edba410c8a1cd9b82cc",
}

func TestReleasedDatasetsDoNotChange(t *testing.T) {
	datasets, err := builtin.List()
	require.NoError(t, err)

	got := map[string]string{}
	for _, d := range datasets {
		got[d.Name] = d.ContentSHA256
	}

	assert.Equal(t, released, got)
}

func TestCatalogMatchesContent(t *testing.T) {
	datasets, err := builtin.List()
	require.NoError(t, err)

	total := 0

	for _, d := range datasets {
		t.Run(d.Name, func(t *testing.T) {
			assert.NotEmpty(t, d.DisplayName)
			assert.NotEmpty(t, d.Source)
			assert.NotEmpty(t, d.License)

			f, err := content.Open(d.Name)
			require.NoError(t, err)
			defer f.Close()

			data, err := io.ReadAll(f)
			require.NoError(t, err)

			total += len(data)
			sum := sha256.Sum256(data)
			assert.Equal(t, d.ContentSHA256, hex.EncodeToString(sum[:]))
			assert.Equal(t, d.ContentSize, int64(len(data)))

			f2, err := content.Open(d.Name)
			require.NoError(t, err)
			defer f2.Close()

			requests, err := dataset.ReadRequests(f2, 0, math.MaxInt)
			require.NoError(t, err)
			checkSummary(t, d.Summary, requests)
		})
	}

	assert.LessOrEqual(t, total, 20<<20)
}

func checkSummary(t *testing.T, summary v1.DatasetSummary, requests []dataset.Request) {
	t.Helper()

	var inputs, outputs []int

	shared, known, input := 0, 0, 0

	for _, r := range requests {
		assert.NotEmpty(t, r.Text)

		inputs = append(inputs, r.InputTokens)
		outputs = append(outputs, r.OutputTokens)
		input += r.InputTokens

		if r.SharedPrefixTokens != nil {
			shared += *r.SharedPrefixTokens
			known++
		}
	}

	assert.Equal(t, summary.Requests, len(requests))
	assert.Equal(t, summary.PrefixUnknownRequests, len(requests)-known)
	assert.Zero(t, summary.ExcludedRequests)
	require.NotNil(t, summary.SharedPrefixRatio)
	assert.InDelta(t, float64(shared)/float64(input), *summary.SharedPrefixRatio, 1e-3)

	for _, dim := range []struct {
		values    []int
		stats     v1.DatasetTokenStats
		histogram *v1.DatasetHistogram
	}{{inputs, summary.InputTokens, summary.InputHistogram}, {outputs, summary.OutputTokens, summary.OutputHistogram}} {
		slices.Sort(dim.values)

		sum := 0
		for _, v := range dim.values {
			sum += v
		}

		n := len(dim.values)
		assert.InDelta(t, float64(sum)/float64(n), dim.stats.Mean, 0.1)
		assert.InDelta(t, dim.values[(n+1)/2-1], dim.stats.P50, 1e-9)
		assert.InDelta(t, dim.values[(n*9+9)/10-1], dim.stats.P90, 1e-9)
		assert.InDelta(t, dim.values[n-1], dim.stats.Max, 1e-9)

		edges, counts := dim.histogram.Edges, dim.histogram.Counts
		require.Len(t, edges, len(counts)+1)

		got := make([]int, len(counts))

		for _, v := range dim.values {
			i := 0
			for i < len(counts)-1 && float64(v) >= edges[i+1] {
				i++
			}

			got[i]++
		}

		assert.Equal(t, counts, got)
	}
}

func TestLookup(t *testing.T) {
	datasets, err := builtin.List()
	require.NoError(t, err)
	require.NotEmpty(t, datasets)

	got, err := builtin.Get(datasets[0].Name)
	require.NoError(t, err)
	assert.Equal(t, &datasets[0], got)

	got, err = builtin.Get("missing")
	require.NoError(t, err)
	assert.Nil(t, got)

	_, err = content.Open("missing")
	assert.ErrorIs(t, err, fs.ErrNotExist)
}
