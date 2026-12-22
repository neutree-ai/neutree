package router

import (
	"sync/atomic"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

type RRPicker struct {
	next atomic.Uint64
}

func (p *RRPicker) Pick(ctx PickContext, v state.RuntimeView) (state.PodTarget, error) {
	n := len(v.Pods)
	if n == 0 {
		return state.PodTarget{}, ErrNoBackend
	}

	excludeUID := ""
	if ctx != nil {
		excludeUID = ctx.ExcludeUID()
	}

	start := int((p.next.Add(1) - 1) % uint64(n))
	now := time.Now().UnixNano()

	for i := range n {
		c := v.Pods[(start+i)%n]
		if c.UID == excludeUID || (c.Load != nil && c.Load.CoolUntil.Load() > now) {
			continue
		}

		return c, nil
	}

	return state.PodTarget{}, ErrNoBackend
}
