package callout

import (
	"fmt"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
)

func BenchmarkStreamCalloutOutputBuffer(b *testing.B) {
	for _, size := range []int{64 << 10, 128 << 10, 256 << 10} {
		for _, chunk := range []int{512, 4096} {
			b.Run(benchmarkName(size, chunk), func(b *testing.B) {
				replacement := strings.Repeat("x", chunk)
				b.ReportAllocs()
				b.SetBytes(int64(size))
				b.ResetTimer()

				for i := 0; i < b.N; i++ {
					s := &streamCallout{queue: []*streamEntry{{event: protocol.Event{Index: 0}}}}
					entry := s.queue[0]
					for written := 0; written < size; written += chunk {
						entry.ready = false
						entry.pending = replacement
						s.approveEntries(0, blockText, chunk, replacement)
					}
					if len(entry.output) != size {
						b.Fatalf("output bytes = %d, want %d", len(entry.output), size)
					}
				}
			})
		}
	}
}

func benchmarkName(size, chunk int) string {
	return fmt.Sprintf("%s/%s", formatBytes(size), formatBytes(chunk))
}

func formatBytes(n int) string {
	if n%(1<<20) == 0 {
		return fmt.Sprintf("%dMiB", n>>20)
	}
	if n%1024 == 0 {
		return fmt.Sprintf("%dKiB", n>>10)
	}
	return fmt.Sprintf("%dB", n)
}
