//go:build !race

package protocol

import (
	"fmt"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/alloctest"
)

// A failure of these tests means that a change made the normal path more expensive. Raise a number
// only when the extra cost has a reason. BenchmarkRequest and BenchmarkStream show where it goes.

// TestRequestAllocations has room for half a copy of the body, because each needless copy or decode
// of the whole body adds at least one. The room in the count is about six for each tool and message.
func TestRequestAllocations(t *testing.T) {
	usual := map[string]struct{ bodies, count float64 }{
		"openai.chat/openai.chat":               {0.02, 33},
		"openai.chat/anthropic.messages":        {5.9, 2250},
		"openai.chat/openai.responses":          {6.2, 2460},
		"anthropic.messages/openai.chat":        {6.6, 2620},
		"anthropic.messages/anthropic.messages": {1.5, 520},
		"anthropic.messages/openai.responses":   {6.5, 2670},
		"openai.responses/openai.chat":          {6.4, 2810},
		"openai.responses/anthropic.messages":   {6.0, 2650},
		"openai.responses/openai.responses":     {1.8, 1110},
	}
	for _, from := range benchWires {
		raw := agentRequest(t, from)
		for _, to := range benchWires {
			name := fmt.Sprintf("%s/%s", from, to)
			t.Run(name, func(t *testing.T) {
				size, count := alloctest.Measure(func() {
					if _, err := forwardRequest(raw, from, to); err != nil {
						t.Fatal(err)
					}
				})
				want, bodies := usual[name], size/float64(len(raw))
				if bodies > want.bodies+0.5 || count > want.count*1.2+10 {
					t.Errorf("allocated %.2f times the body in %.0f allocations, usually %.2f and %.0f", bodies, count, want.bodies, want.count)
				}
			})
		}
	}
}

// TestStreamAllocations has room for four allocations for each delta. One more map or JSON value
// that is built or parsed for each delta needs more. The size limit is for work that grows with the
// length of the stream: a copy of the text so far adds 2.5 KB for each of these 1000 deltas.
func TestStreamAllocations(t *testing.T) {
	const maxDeltaBytes = 3500
	usual := map[string][4]float64{ // in the order of benchKinds
		"openai.chat/openai.chat":               {14, 14, 17, 15},
		"openai.chat/anthropic.messages":        {20, 20, 23, 29},
		"openai.chat/openai.responses":          {25, 25, 27, 33},
		"anthropic.messages/openai.chat":        {19, 19, 21, 22},
		"anthropic.messages/anthropic.messages": {14, 14, 14, 14},
		"anthropic.messages/openai.responses":   {23, 23, 22, 23},
		"openai.responses/openai.chat":          {16, 16, 18, 23},
		"openai.responses/anthropic.messages":   {15, 15, 15, 20},
		"openai.responses/openai.responses":     {11, 11, 11, 15},
	}
	for _, from := range benchWires {
		for i, kind := range benchKinds {
			raw := rawStream(t, from, kind)
			for _, to := range benchWires {
				name := fmt.Sprintf("%s/%s", from, to)
				t.Run(name+"/"+kind, func(t *testing.T) {
					size, count := alloctest.Measure(func() { relayStream(t, raw, from, to, kind) })
					if size /= benchDeltas; size > maxDeltaBytes {
						t.Errorf("%.0f bytes for each delta, limit %d", size, maxDeltaBytes)
					}
					if count /= benchDeltas; count > usual[name][i]+4 {
						t.Errorf("%.1f allocations for each delta, usually %.0f", count, usual[name][i])
					}
				})
			}
		}
	}
}
