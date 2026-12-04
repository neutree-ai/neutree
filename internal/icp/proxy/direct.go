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

const backendDirect = "direct"
const modelsPath = "/v1/models"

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
	list := x.access.listPath
	var policy *state.ModelRoute

	if r.EndpointType == "external" {
		if list != "" {
			x.Status = http.StatusOK

			w.Header().Set("Cache-Control", "private, no-store")

			return writeModelList(w, r, x.APIKey, list == anthropicModelsPath)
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

	if list != "" {
		// The IE list is personalized here; fetch the whole page even when
		// the client cached a previous policy's representation.
		for _, h := range []string{"Range", "If-Range", "If-Modified-Since", "If-None-Match"} {
			out.Header.Del(h)
		}

		out.Header.Set("Accept-Encoding", "identity")

		suffix = modelsPath
	}

	consumer := x.Consumer
	tried := make(map[targetKey]bool)
	canReplay := x.replay != nil || out.Body == nil || out.Body == http.NoBody

	for n := 1; ; n++ {
		a := Attempt{Request: &x.RequestContext, Number: n, model: x.Model, policy: policy}
		provider := state.Upstream{Name: r.EndpointName, URL: r.TargetURL, Internal: true}

		if policy != nil {
			target, release, ok := s.leases.pick(key, *policy, tried)
			if !ok {
				return router.ErrNoBackend
			}

			a.release = release
			provider = r.Upstreams[target.Upstream]
			a.model = target.UpstreamModel
			a.CanRetry = n <= policy.MaxAttempts && len(tried) < len(policy.Targets) && canReplay
		}

		a.provider = &provider
		a.Target.URL = provider.URL
		a.UpstreamProtocol = x.targetWire(provider.UpstreamProtocol, r)

		x.Upstream, x.UpstreamModel = provider.Name, a.model

		again, err := s.attempt(w, out, x, &a, suffix, suffix, r, a.CanRetry)
		if !again || out.Context().Err() != nil {
			return err
		}

		x.resetResponse(consumer)
	}
}

func (x *exchange) targetWire(provider string, r state.Route) protocol.ID {
	if provider != "" {
		return protocol.ID(provider)
	}

	if x.managed {
		if id := r.ProtocolFor(x.Model); id != "" {
			return protocol.ID(id)
		}

		if x.Wire.Path() != "" {
			return protocol.OpenAIChat
		}
	}

	return x.Wire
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

func (a *Attempt) allows(condition string) bool {
	return a.policy == nil || condition != "" && slices.Contains(a.policy.RetryableConditions, condition)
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
		return a.allows("timeout")
	}

	return errors.Is(err, router.ErrNoBackend) && a.allows("http_503")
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

func writeModelList(w http.ResponseWriter, route state.Route, key *state.APIKey, anthropic bool) error {
	data := make([]Record, 0, len(route.ModelRoutes))

	for _, r := range route.ModelRoutes {
		if !permitsModel(key, route, r.Model) {
			continue
		}

		if anthropic {
			data = append(data, Record{"id": r.Model, "type": "model", "display_name": r.Model, "created_at": "2025-01-01T00:00:00Z"})
		} else {
			data = append(data, Record{"id": r.Model, "object": "model", "owned_by": "external-endpoint", "created": 0})
		}
	}

	page := Record{"data": data}
	if anthropic {
		page["has_more"] = false
		if len(data) > 0 {
			page["first_id"], page["last_id"] = data[0]["id"], data[len(data)-1]["id"]
		}
	} else {
		page["object"] = "list"
	}

	w.Header().Set("Content-Type", jsonMediaType)

	return json.NewEncoder(w).Encode(page)
}
