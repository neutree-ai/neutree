package event

import (
	"container/list"
	"context"
	"sync"
)

type bucket struct {
	pending list.List
	keys    map[string]*list.Element
}

func (b *bucket) pop() Event {
	e, ok := b.pending.Remove(b.pending.Front()).(Event)
	if !ok {
		panic("mailbox contains a non-event")
	}

	delete(b.keys, e.Key)

	return e
}

// Latest coalesces pending events by kind and key. Each kind retains up to
// capacity distinct keys; active kinds take turns delivering one event.
type Latest struct {
	wake    chan struct{}
	mu      sync.Mutex
	buckets map[Kind]*bucket
	active  []Kind
	limit   int
}

func NewLatest(capacity int) *Latest {
	if capacity < 1 {
		panic("mailbox capacity must be positive")
	}

	return &Latest{wake: make(chan struct{}, 1), limit: capacity, buckets: make(map[Kind]*bucket)}
}

func (q *Latest) Emit(ctx context.Context, e Event) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	q.mu.Lock()

	b := q.buckets[e.Kind]
	if b == nil {
		b = &bucket{keys: make(map[string]*list.Element)}
		q.buckets[e.Kind] = b
	}

	if old := b.keys[e.Key]; old != nil {
		old.Value = e
		b.pending.MoveToBack(old)
	} else {
		if b.pending.Len() == 0 {
			q.active = append(q.active, e.Kind)
		}

		if b.pending.Len() == q.limit {
			b.pop()
		}

		b.keys[e.Key] = b.pending.PushBack(e)
	}
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}

	return nil
}

func (q *Latest) pop() (Event, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if len(q.active) == 0 {
		return Event{}, false
	}

	kind := q.active[0]
	b := q.buckets[kind]
	e := b.pop()

	q.active = q.active[1:]
	if b.pending.Len() > 0 {
		q.active = append(q.active, kind)
	}

	return e, true
}

func (q *Latest) Run(ctx context.Context, apply func(Event)) {
	for ctx.Err() == nil {
		if e, ok := q.pop(); ok {
			apply(e)
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-q.wake:
		}
	}
}
