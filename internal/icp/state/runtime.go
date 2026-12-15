package state

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/event"
)

const (
	ServiceRoute    event.Kind = "service.route"
	EndpointTargets event.Kind = "pod.endpoint_targets"
	BlockHint       event.Kind = "kv.block_hint"
)

type RouteMode string

const (
	Direct      RouteMode = "direct"
	Passthrough RouteMode = "passthrough"
	Delegate    RouteMode = "delegate"
	Invalid     RouteMode = "invalid"
)

type RouteBinding struct {
	Mode                      RouteMode
	RoutingLogic, DelegateURL string
}

type KVHint struct {
	Endpoint, PodUID string
	Hash             uint64
}

// Event keys include the resident pod: two replicas may hold the same block.
func (h KVHint) Event(expires time.Time) event.Event {
	return event.Event{Kind: BlockHint, Key: h.Endpoint + "\x00" + h.PodUID + "\x00" + strconv.FormatUint(h.Hash, 16), Value: h, ExpiresAt: expires}
}

func EndpointTargetsEvent(key string, pods []PodTarget) event.Event {
	return event.Event{Kind: EndpointTargets, Key: key, Value: pods}
}

type PodTarget struct {
	UID, Replica, URL, RoutingLogic string
	Load                            *BackendLoad
	Passthrough                     bool
}

type membership struct {
	pods  []PodTarget
	until time.Time
}

type RuntimeTable struct {
	mu       sync.RWMutex
	members  map[string]membership
	bindings map[string]RouteBinding
	hints    map[KVHint]time.Time
	capacity int
}

func NewRuntime(capacity int) *RuntimeTable {
	return &RuntimeTable{capacity: capacity, members: make(map[string]membership), hints: make(map[KVHint]time.Time)}
}

// EnableServiceRoutes selects authoritative discovery before watchers start.
func (t *RuntimeTable) EnableServiceRoutes() {
	t.bindings = make(map[string]RouteBinding)
}

// EndpointTargets carries a full replacement, including an empty set on deletion.
// BlockHint carries one absolute residency fact; a zero expiry retracts it.
func (t *RuntimeTable) Apply(e event.Event) {
	t.mu.Lock()
	defer t.mu.Unlock()

	switch e.Kind {
	case ServiceRoute:
		if binding, ok := e.Value.(RouteBinding); ok && binding.Mode != "" {
			t.bindings[e.Key] = binding
		} else {
			delete(t.bindings, e.Key)
		}
	case EndpointTargets:
		pods, ok := e.Value.([]PodTarget)
		if !ok {
			return
		}

		if len(pods) == 0 {
			delete(t.members, e.Key)
			return
		}

		pods = slices.Clone(pods)
		slices.SortFunc(pods, func(a, b PodTarget) int { return cmp.Compare(a.UID, b.UID) })
		old := t.members[e.Key].pods

		for i := range pods {
			if pods[i].RoutingLogic == "" {
				pods[i].RoutingLogic = "roundrobin"
			}

			j, ok := slices.BinarySearchFunc(old, pods[i].UID, func(p PodTarget, id string) int { return cmp.Compare(p.UID, id) })
			if ok {
				pods[i].Load = old[j].Load
			} else {
				pods[i].Load = NewLoad(t.capacity)
			}
		}

		m := t.members[e.Key]
		if !slices.Equal(old, pods) {
			m.pods = pods
		}

		m.until = e.ExpiresAt
		t.members[e.Key] = m
	case BlockHint:
		hint, ok := e.Value.(KVHint)
		if !ok {
			return
		}

		if e.ExpiresAt.IsZero() {
			delete(t.hints, hint)
		} else {
			t.hints[hint] = e.ExpiresAt
		}
	}
}

func (t *RuntimeTable) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		select {
		case now := <-tick.C:
			t.Expire(now)
		case <-ctx.Done():
			return
		}
	}
}

func (t *RuntimeTable) Expire(now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for k, v := range t.members {
		if !v.until.IsZero() && !now.Before(v.until) {
			delete(t.members, k)
		}
	}

	for k, v := range t.hints {
		if !now.Before(v) {
			delete(t.hints, k)
		}
	}
}

type RuntimeView struct {
	Binding  RouteBinding
	Pods     []PodTarget
	Endpoint string
	table    *RuntimeTable
	now      time.Time
}

func (t *RuntimeTable) View(endpoint string, now time.Time) RuntimeView {
	t.mu.RLock()
	defer t.mu.RUnlock()
	v := RuntimeView{table: t, now: now, Endpoint: endpoint}

	if t.bindings != nil {
		v.Binding = t.bindings[endpoint]
		if v.Binding.Mode != Direct && v.Binding.Mode != Passthrough {
			return v
		}
	}

	m := t.members[endpoint]

	if m.until.IsZero() || now.Before(m.until) {
		v.Pods = m.pods
	}

	if t.bindings == nil && len(v.Pods) > 0 {
		v.Binding = RouteBinding{Mode: Direct, RoutingLogic: v.Pods[0].RoutingLogic}
		if v.Pods[0].Passthrough {
			v.Binding.Mode = Passthrough
		}
	}

	return v
}

func (v RuntimeView) LookupKVHints(blocks []uint64) map[string]int {
	scores := make(map[string]int)

	v.table.mu.RLock()
	defer v.table.mu.RUnlock()

	for _, p := range v.Pods {
		for _, b := range blocks {
			if v.now.Before(v.table.hints[KVHint{v.Endpoint, p.UID, b}]) {
				scores[p.UID]++
			}
		}
	}

	return scores
}

func (t *RuntimeTable) Endpoints() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()

	out := make([]string, 0, len(t.members))
	for k := range t.members {
		out = append(out, k)
	}

	return out
}

type BackendLoad struct {
	Inflight, Waiting atomic.Int64
	CoolUntil         atomic.Int64
	slots             chan struct{}
	mu                sync.Mutex
	window            [60]sample
}

type sample struct {
	second, arrivals, finished int64
	latency                    time.Duration
}

func NewLoad(limit int) *BackendLoad {
	b := &BackendLoad{}
	if limit > 0 {
		b.slots = make(chan struct{}, limit)
	}

	return b
}
