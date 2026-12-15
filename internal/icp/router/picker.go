package router

import (
	"errors"
	"sync/atomic"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

type RouteSignals struct {
	Endpoint, Session string
	PrefixHash        uint64
	HasPrefix         bool
	ExcludeUID        string // a request has at most one previously attempted backend
}

type EndpointPicker interface {
	Pick(RouteSignals, state.RuntimeView) (state.PodTarget, error)
}

type Registry map[string]EndpointPicker

func NewRegistry() Registry {
	rr := &RRPicker{}
	return Registry{"rr": rr, "roundrobin": rr}
}

func (r Registry) Resolve(logic string) EndpointPicker {
	if p := r[logic]; p != nil {
		return p
	}

	if p := r["roundrobin"]; p != nil {
		return p
	}

	return &RRPicker{}
}

var ErrNoBackend = errors.New("no available inference backend")

type RRPicker struct {
	next atomic.Uint64
}

func (p *RRPicker) Pick(s RouteSignals, v state.RuntimeView) (state.PodTarget, error) {
	n := len(v.Pods)
	if n == 0 {
		return state.PodTarget{}, ErrNoBackend
	}

	start := int((p.next.Add(1) - 1) % uint64(n))
	now := time.Now().UnixNano()

	for i := range n {
		c := v.Pods[(start+i)%n]
		if c.UID == s.ExcludeUID || (c.Load != nil && c.Load.CoolUntil.Load() > now) {
			continue
		}

		return c, nil
	}

	return state.PodTarget{}, ErrNoBackend
}
