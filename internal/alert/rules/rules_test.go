package rules

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/neutree-ai/neutree/internal/alert"
)

type timedRule struct {
	interval time.Duration
	work     time.Duration

	mu        sync.Mutex
	starts    []time.Time
	deadlines []time.Duration
	running   int32
	overlap   bool
}

func (r *timedRule) Name() string            { return "timed" }
func (r *timedRule) Interval() time.Duration { return r.interval }

func (r *timedRule) Evaluate(ctx context.Context) ([]alert.PostableAlert, error) {
	if atomic.AddInt32(&r.running, 1) > 1 {
		r.overlap = true
	}
	defer atomic.AddInt32(&r.running, -1)

	now := time.Now()

	r.mu.Lock()
	r.starts = append(r.starts, now)

	if deadline, ok := ctx.Deadline(); ok {
		r.deadlines = append(r.deadlines, deadline.Sub(now))
	}
	r.mu.Unlock()

	time.Sleep(r.work)

	return nil, nil
}

// Rounds start every interval however long a round takes, never overlap, and
// each gets the interval as its deadline.
func TestRunNonSliding(t *testing.T) {
	rule := &timedRule{interval: 200 * time.Millisecond, work: 120 * time.Millisecond}

	ctx, cancel := context.WithTimeout(context.Background(), 1100*time.Millisecond)
	defer cancel()

	Run(ctx, nil, rule)

	rule.mu.Lock()
	defer rule.mu.Unlock()

	assert.GreaterOrEqual(t, len(rule.starts), 5)

	for i := 1; i < len(rule.starts); i++ {
		gap := rule.starts[i].Sub(rule.starts[i-1])
		assert.Less(t, gap, 280*time.Millisecond, "round %d started %v after the previous one", i, gap)
	}

	for _, d := range rule.deadlines {
		assert.LessOrEqual(t, d, rule.interval)
	}

	assert.Len(t, rule.deadlines, len(rule.starts))
	assert.False(t, rule.overlap)
}

// A round longer than the interval delays the next one instead of overlapping it.
func TestRunLateRoundDoesNotOverlap(t *testing.T) {
	rule := &timedRule{interval: 100 * time.Millisecond, work: 250 * time.Millisecond}

	ctx, cancel := context.WithTimeout(context.Background(), 900*time.Millisecond)
	defer cancel()

	Run(ctx, nil, rule)

	rule.mu.Lock()
	defer rule.mu.Unlock()

	assert.False(t, rule.overlap)
	assert.GreaterOrEqual(t, len(rule.starts), 2)

	for i := 1; i < len(rule.starts); i++ {
		assert.GreaterOrEqual(t, rule.starts[i].Sub(rule.starts[i-1]), rule.work)
	}
}
