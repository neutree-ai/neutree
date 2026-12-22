package state

import (
	"cmp"
	"slices"
	"sync"

	"github.com/neutree-ai/neutree/internal/icp/event"
)

const EndpointTargets event.Kind = "pod.endpoint_targets"

func EndpointTargetsEvent(key string, pods []PodTarget) event.Event {
	return event.Event{Kind: EndpointTargets, Key: key, Value: pods}
}

type PodTarget struct {
	UID, Replica, URL, RoutingLogic string
	Load                            *BackendLoad
	Passthrough                     bool
}

type BackendTable struct {
	mu                       sync.RWMutex
	members                  map[string][]PodTarget
	maxConnectionsPerBackend int
}

func NewBackend(maxConnectionsPerBackend int) *BackendTable {
	return &BackendTable{
		members:                  make(map[string][]PodTarget),
		maxConnectionsPerBackend: maxConnectionsPerBackend,
	}
}

func (t *BackendTable) Apply(e event.Event) {
	if e.Kind != EndpointTargets {
		return
	}

	pods, ok := e.Value.([]PodTarget)
	if !ok {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if len(pods) == 0 {
		delete(t.members, e.Key)
		return
	}

	pods = slices.Clone(pods)
	slices.SortFunc(pods, func(a, b PodTarget) int { return cmp.Compare(a.UID, b.UID) })

	old := t.members[e.Key]

	for i := range pods {
		if pods[i].RoutingLogic == "" {
			pods[i].RoutingLogic = "roundrobin"
		}

		j, ok := slices.BinarySearchFunc(old, pods[i].UID, func(p PodTarget, id string) int { return cmp.Compare(p.UID, id) })
		if ok {
			pods[i].Load = old[j].Load
		} else {
			pods[i].Load = NewLoad(t.maxConnectionsPerBackend)
		}
	}

	t.members[e.Key] = pods
}

type BackendView struct {
	Endpoint string
	Pods     []PodTarget // immutable snapshot replaced on Apply; callers must not mutate
}

func (t *BackendTable) View(endpoint string) BackendView {
	t.mu.RLock()
	defer t.mu.RUnlock()

	return BackendView{Endpoint: endpoint, Pods: t.members[endpoint]}
}

func (t *BackendTable) Endpoints() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()

	out := make([]string, 0, len(t.members))
	for endpoint := range t.members {
		out = append(out, endpoint)
	}

	return out
}
