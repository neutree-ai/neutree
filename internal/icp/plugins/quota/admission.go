// Package quota enforces request limits and token balances for direct inference.
package quota

import (
	"database/sql"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type Plugin struct {
	store     *state.Store
	admission admission
}

func New(store *state.Store, rateDB *sql.DB) *Plugin {
	p := &Plugin{store: store}
	if rateDB != nil {
		p.admission.global = &pgRateCounter{db: rateDB}
	}

	return p
}

// Admission reserves concurrency and checks request rates before reading the body.
func (p *Plugin) Admission() proxy.Plugin {
	return func(*proxy.RequestContext) any { return &p.admission }
}

// Tokens checks the final virtual model and debits once per logical request.
func (p *Plugin) Tokens() proxy.Plugin {
	return func(*proxy.RequestContext) any { return &tokens{store: p.store} }
}

type rateWindow struct {
	start int64
	hits  int
}
type windows struct{ second, minute rateWindow }

type admission struct {
	mu       sync.Mutex
	inflight map[string]int
	rates    map[string]windows
	sweep    int64
	global   *pgRateCounter
}

func (a *admission) acquire(rc *proxy.RequestContext) bool {
	key := rc.APIKey
	if key.Concurrency <= 0 {
		return true
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	if a.inflight[key.ID] >= key.Concurrency {
		return false
	}

	if a.inflight == nil {
		a.inflight = make(map[string]int)
	}

	a.inflight[key.ID]++

	rc.Defer(func() {
		a.mu.Lock()
		defer a.mu.Unlock()

		a.inflight[key.ID]--
		if a.inflight[key.ID] == 0 {
			delete(a.inflight, key.ID)
		}
	})

	return true
}

func (w *rateWindow) hit(now int64, size int64, limit int) int {
	if limit <= 0 {
		return 0
	}

	start := now - now%size
	if w.start != start {
		*w = rateWindow{start: start}
	}

	w.hits++
	if w.hits > limit {
		return int(start + size - now)
	}

	return 0
}

func (a *admission) localRate(k *state.APIKey, now int64) int {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.rates == nil {
		a.rates = make(map[string]windows)
	}

	if now >= a.sweep {
		for id, w := range a.rates {
			if w.second.start+1 <= now && w.minute.start+60 <= now {
				delete(a.rates, id)
			}
		}

		a.sweep = now + 60
	}

	w := a.rates[k.ID]
	retry := w.second.hit(now, 1, k.RPS)

	if retry == 0 {
		retry = w.minute.hit(now, 60, k.RPM)
	}

	a.rates[k.ID] = w

	return retry
}

func (a *admission) OnIngress(rc *proxy.RequestContext) error {
	k := rc.APIKey

	if !a.acquire(rc) {
		return &proxy.HTTPError{Status: 429, Code: "concurrency_exceeded", Message: "Concurrency limit exceeded for this API key"}
	}

	if k.RPS > 0 || k.RPM > 0 {
		retry, ok := a.global.hit(rc.Request.Context(), k)
		if !ok {
			retry = a.localRate(k, time.Now().Unix())
		}

		if retry > 0 {
			return &proxy.HTTPError{Status: 429, Code: "rate_limit_exceeded", Message: "Request rate limit exceeded for this API key",
				Header: http.Header{"Retry-After": {strconv.Itoa(retry)}}}
		}
	}

	return nil
}

type tokens struct {
	store   *state.Store
	buckets []state.QuotaBucket
}

func (p *tokens) OnRequest(rc *proxy.RequestContext) error {
	route := rc.Config.Routes[rc.RouteKey]
	balances := p.store.Balances()

	for b := range rc.APIKey.QuotaBuckets() {
		if b.Model != "" && (b.Model != rc.Model || b.Type != "" && b.Type != route.EndpointType || b.Endpoint != "" && b.Endpoint != route.EndpointName) {
			continue
		}

		if v := balances[b]; v != nil && v.Load() <= 0 {
			return &proxy.HTTPError{Status: 429, Code: "quota_exceeded", Message: "Token quota exceeded for this API key"}
		}

		p.buckets = append(p.buckets, b)
	}

	return nil
}

func (p *tokens) OnComplete(rc *proxy.RequestContext) {
	if rc.Status != 200 || rc.Consumer == "" || rc.Usage == nil || rc.Usage.Total <= 0 {
		return
	}
	// A long stream can span several refreshes before its usage is known.
	balances := p.store.Balances()
	for _, b := range p.buckets {
		if v := balances[b]; v != nil {
			v.Add(-rc.Usage.Total)
		}
	}
}
