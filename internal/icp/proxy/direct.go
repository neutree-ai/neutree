package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/router"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

var errMultipartMapping = errors.New("model mapping requires a JSON request")

type targetKey struct{ route, model, provider, upstreamModel string }
type targetLeases struct {
	mu     sync.Mutex
	active map[targetKey]int
}

// Select and reserve together so simultaneous requests observe the same capacity.
func (l *targetLeases) pick(route string, model state.ModelRoute, tried map[targetKey]bool) (state.ModelTarget, func(), bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var selected state.ModelTarget
	var key targetKey
	var total float64

	for _, t := range model.Targets {
		k := targetKey{route, model.Model, t.Upstream, t.UpstreamModel}
		if tried[k] || t.Weight <= 0 || t.MaxInflightRequests > 0 && l.active[k] >= t.MaxInflightRequests {
			continue
		}

		if total != 0 && t.Priority > selected.Priority {
			continue
		}

		if total == 0 || t.Priority < selected.Priority {
			total = 0
		}

		total += float64(t.Weight)
		if rand.Float64()*total < float64(t.Weight) { //nolint:gosec // weighted load balancing
			key, selected = k, t
		}
	}

	if total == 0 {
		return selected, nil, false
	}

	if l.active == nil {
		l.active = make(map[targetKey]int)
	}

	l.active[key]++
	tried[key] = true

	return selected, func() {
		l.mu.Lock()
		defer l.mu.Unlock()

		l.active[key]--
		if l.active[key] == 0 {
			delete(l.active, key)
		}
	}, true
}

func (s *Server) forwardDirect(w http.ResponseWriter, out *http.Request, x *exchange, key, suffix string, r state.Route) error {
	models := x.IsDirectModelList()
	var policy *state.ModelRoute

	if r.EndpointType == "external" {
		if models {
			x.Status = http.StatusOK
			return writeModelList(w, r, x.APIKey, strings.TrimSuffix(suffix, "/") == anthropicModelsPath)
		}

		for i := range r.ModelRoutes {
			if r.ModelRoutes[i].Model == x.Model {
				policy = &r.ModelRoutes[i]
				break
			}
		}

		if policy == nil {
			return bad(errors.New("no upstream configured for requested model"))
		}
	} else if r.TargetURL == "" {
		return router.ErrNoBackend
	}

	if models {
		// The IE list is personalized here; fetch the whole page even when
		// the client cached a previous policy's representation.
		for _, h := range []string{"Range", "If-Range", "If-Modified-Since", "If-None-Match"} {
			out.Header.Del(h)
		}

		out.Header.Set("Accept-Encoding", "identity")

		suffix = modelsPath
	}

	consumer := x.Consumer
	canReplay := x.replay != nil || out.Body == nil || out.Body == http.NoBody
	var target state.ModelTarget
	var release func()
	var reserveRetry func(string) bool

	if policy != nil {
		tried := make(map[targetKey]bool)
		var ok bool

		target, release, ok = s.leases.pick(key, *policy, tried)
		if !ok {
			return router.ErrNoBackend
		}

		// Keep the original response unless a different target has capacity.
		reserveRetry = func(condition string) bool {
			if condition == "" || !slices.Contains(policy.RetryableConditions, condition) {
				return false
			}

			target, release, ok = s.leases.pick(key, *policy, tried)

			return ok
		}

		// Cancellation can stop the loop before a reserved retry starts.
		defer func() {
			if release != nil {
				release()
			}
		}()
	}

	for n := 1; ; n++ {
		a := Attempt{Request: &x.RequestContext, Number: n, model: x.Model, reserveRetry: reserveRetry}
		provider := state.Upstream{Name: r.EndpointName, URL: r.TargetURL, Internal: true}

		if policy != nil {
			a.release, release = release, nil
			provider = r.Upstreams[target.Upstream]
			a.model = target.UpstreamModel
			a.CanRetry = n <= policy.MaxAttempts && canReplay
		}

		a.provider = &provider
		a.Target.URL = provider.URL
		a.UpstreamProtocol = x.targetWire(provider.SupportedProtocols, r)

		x.Upstream, x.UpstreamModel = provider.Name, a.model

		again, err := s.attempt(w, out, x, &a, suffix, suffix, r, a.CanRetry)
		if !again || out.Context().Err() != nil {
			return err
		}

		x.resetResponse(consumer)
	}
}

func (a *Attempt) upstreamRequest(ctx context.Context, out *http.Request, path string, body []byte) (*http.Request, error) {
	p := a.provider
	if p != nil && !p.Internal {
		base, err := url.Parse(p.URL)
		if err != nil {
			return nil, errors.New("invalid external upstream address")
		}

		if strings.Trim(base.Path, "/") != "" {
			if rest, ok := strings.CutPrefix(path, "/v1/"); ok {
				path = "/" + rest
			}
		}
	}

	req, err := upstreamRequest(out, ctx, a.Target.URL, path, body)
	if err != nil || p == nil {
		return req, err
	}

	for _, h := range []string{"Authorization", "X-Api-Key", "Kong_Apikey", "X-Consumer-ID", "X-Consumer-Custom-ID",
		"X-Consumer-Username", "X-Credential-Identifier", "X-Anonymous-Consumer"} {
		req.Header.Del(h)
	}

	if !p.Internal {
		cleanInternal(req.Header)

		if p.AuthHeader != "" {
			req.Header.Set("Authorization", p.AuthHeader)
		}
	}

	return req, nil
}

func (a *Attempt) retryTransport(err error) bool {
	if !a.CanRetry || err == nil {
		return false
	}

	if a.provider == nil {
		return true
	}
	var network net.Error

	if errors.As(err, &network) && network.Timeout() {
		return a.reserveRetry("timeout")
	}

	return errors.Is(err, router.ErrNoBackend) && a.reserveRetry("http_503")
}

func firstErrorCondition(f protocol.Frame) string {
	type detail struct{ Type, Code string }
	var v struct {
		Error    detail
		Response struct{ Error detail }
	}

	if json.Unmarshal(f.Data, &v) != nil {
		return ""
	}

	for _, reason := range []string{v.Error.Type, v.Error.Code, v.Response.Error.Type, v.Response.Error.Code} {
		switch reason {
		case "overloaded_error", "server_overloaded":
			return "http_503"
		case "rate_limit_error", "rate_limit_exceeded":
			return "http_429"
		}
	}

	return ""
}
