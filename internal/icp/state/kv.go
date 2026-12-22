package state

import (
	"strconv"
	"sync"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/event"
)

const BlockHint event.Kind = "kv.block_hint"

type KVHint struct {
	Endpoint, PodUID string
	Hash             uint64
}

// Event keys include the resident pod because two replicas may hold the same block.
func (h KVHint) Event(expires time.Time) event.Event {
	return event.Event{
		Kind:      BlockHint,
		Key:       h.Endpoint + "\x00" + h.PodUID + "\x00" + strconv.FormatUint(h.Hash, 16),
		Value:     h,
		ExpiresAt: expires,
	}
}

// KVTable stores approximate KV block residency hints independently from BackendTable;
// it is wired only when a KV-aware event source and picker are enabled.
type KVTable struct {
	mu    sync.RWMutex
	hints map[KVHint]time.Time
}

func NewKVTable() *KVTable {
	return &KVTable{hints: make(map[KVHint]time.Time)}
}

func (t *KVTable) Apply(e event.Event) {
	if e.Kind != BlockHint {
		return
	}

	hint, ok := e.Value.(KVHint)
	if !ok {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if e.ExpiresAt.IsZero() {
		delete(t.hints, hint)
		return
	}

	t.hints[hint] = e.ExpiresAt
}

func (t *KVTable) Expire(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for hint, expires := range t.hints {
		if !now.Before(expires) {
			delete(t.hints, hint)
		}
	}
}

func (t *KVTable) Lookup(view BackendView, blocks []uint64, now time.Time) map[string]int {
	scores := make(map[string]int)
	if len(blocks) == 0 {
		return scores
	}

	t.mu.RLock()
	defer t.mu.RUnlock()

	for _, pod := range view.Pods {
		for _, block := range blocks {
			if now.Before(t.hints[KVHint{Endpoint: view.Endpoint, PodUID: pod.UID, Hash: block}]) {
				scores[pod.UID]++
			}
		}
	}

	return scores
}
