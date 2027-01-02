// Package alloctest measures allocations for tests that bound the cost of the request path.
package alloctest

import (
	"runtime"
	"runtime/debug"
)

// Measure returns the bytes and the number of allocations of one call of f. It counts all
// goroutines. Like testing.AllocsPerRun it uses one processor and a call to warm up. It also stops
// the collector, which would empty the buffer pools of encoding/json at a random time.
func Measure(f func()) (size, count float64) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	f()

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)

	return float64(after.TotalAlloc - before.TotalAlloc), float64(after.Mallocs - before.Mallocs)
}

// Live returns the bytes that are still reachable.
func Live() float64 {
	// A pool keeps its buffers for one more collection.
	for range 3 {
		runtime.GC()
	}

	var m runtime.MemStats

	runtime.ReadMemStats(&m)

	return float64(m.HeapAlloc)
}
