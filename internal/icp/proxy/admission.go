package proxy

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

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

func (a *admission) acquire(rc *RequestContext) bool {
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

type quotaPlugin struct {
	admission *admission
	store     *state.Store
	route     state.Route
	buckets   []state.QuotaBucket
}

func (p *quotaPlugin) OnRequest(rc *RequestContext) error {
	k := rc.APIKey

	if !p.admission.acquire(rc) {
		return &HTTPError{Status: 429, Code: "concurrency_exceeded", Message: "Concurrency limit exceeded for this API key"}
	}

	if k.RPS > 0 || k.RPM > 0 {
		retry, ok := p.admission.global.hit(rc.Request.Context(), k)
		if !ok {
			retry = p.admission.localRate(k, time.Now().Unix())
		}

		if retry > 0 {
			return &HTTPError{Status: 429, Code: "rate_limit_exceeded", Message: "Request rate limit exceeded for this API key",
				Header: http.Header{"Retry-After": {strconv.Itoa(retry)}}}
		}
	}

	balances := p.store.Balances()

	for b := range k.QuotaBuckets() {
		if b.Model != "" && (b.Model != rc.Model || b.Type != "" && b.Type != p.route.EndpointType || b.Endpoint != "" && b.Endpoint != p.route.EndpointName) {
			continue
		}

		if v := balances[b]; v != nil && v.Load() <= 0 {
			return &HTTPError{Status: 429, Code: "quota_exceeded", Message: "Token quota exceeded for this API key"}
		}

		p.buckets = append(p.buckets, b)
	}

	return nil
}

func (p *quotaPlugin) OnComplete(rc *RequestContext) {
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
