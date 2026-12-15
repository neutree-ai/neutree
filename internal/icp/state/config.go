package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strings"
	"sync/atomic"
	"unicode"

	"github.com/neutree-ai/neutree/internal/icp/event"
)

const (
	ConfigReplace event.Kind = "config.snapshot"
	RouteUpsert   event.Kind = "route.upsert"
	RouteDelete   event.Kind = "route.delete"
	PolicyUpsert  event.Kind = "policy.upsert"
	PolicyDelete  event.Kind = "policy.delete"
)

func ConfigReplaceEvent(cfg ConfigSnapshot) event.Event {
	return event.Event{Kind: ConfigReplace, Value: cfg}
}

func RouteUpsertEvent(key string, route Route) event.Event {
	return event.Event{Kind: RouteUpsert, Key: key, Value: route}
}

func RouteDeleteEvent(key string) event.Event {
	return event.Event{Kind: RouteDelete, Key: key}
}

func PolicyUpsertEvent(key string, policy PolicyChain) event.Event {
	return event.Event{Kind: PolicyUpsert, Key: key, Value: policy}
}

func PolicyDeleteEvent(key string) event.Event {
	return event.Event{Kind: PolicyDelete, Key: key}
}

type Upstream struct {
	Name               string   `json:"name"`
	URL                string   `json:"url"`
	Internal           bool     `json:"internal,omitempty"`
	AuthHeader         string   `json:"auth_header,omitempty"`
	SupportedProtocols []string `json:"supported_protocols,omitempty"`
}

type ModelTarget struct {
	Upstream            string `json:"upstream"`
	UpstreamModel       string `json:"upstream_model"`
	Priority            int    `json:"priority"`
	Weight              int    `json:"weight"` // resolved by the compiler, missing spec weight becomes 1
	MaxInflightRequests int    `json:"max_inflight_requests"`
}

type ModelRoute struct {
	Model               string        `json:"model"`
	MaxAttempts         int           `json:"max_attempts"`
	RetryableConditions []string      `json:"retryable_conditions"`
	Targets             []ModelTarget `json:"targets"`
}

type Route struct {
	Workspace          string                                `json:"workspace,omitempty"`
	EndpointType       string                                `json:"endpoint_type,omitempty"`
	EndpointName       string                                `json:"endpoint_name,omitempty"`
	TargetURL          string                                `json:"target_url,omitempty"`
	Upstreams          map[string]Upstream                   `json:"upstreams,omitempty"`
	ModelRoutes        []ModelRoute                          `json:"model_routes,omitempty"`
	SupportedProtocols []string                              `json:"supported_protocols,omitempty"`
	ModelProtocols     map[string][]string                   `json:"model_protocols,omitempty"`
	RoutingLogic       string                                `json:"routing_logic"`
	ModelDefaults      map[string]map[string]json.RawMessage `json:"model_defaults"`
}

func (r Route) ProtocolsFor(model string) []string {
	if ids, ok := r.ModelProtocols[model]; ok {
		return ids
	}

	return r.SupportedProtocols
}

// ValidateProtocols checks the route and model protocol declarations before publication.
func (r Route) ValidateProtocols() error {
	valid := func(s string) bool {
		return s != "" && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
	}

	validate := func(ids []string) error {
		seen := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			_, duplicate := seen[id]
			if !valid(id) || duplicate {
				return fmt.Errorf("invalid or duplicate protocol %q", id)
			}

			seen[id] = struct{}{}
		}

		return nil
	}
	if err := validate(r.SupportedProtocols); err != nil {
		return err
	}

	for name, upstream := range r.Upstreams {
		if err := validate(upstream.SupportedProtocols); err != nil {
			return fmt.Errorf("upstream %q: %w", name, err)
		}
	}

	for model, ids := range r.ModelProtocols {
		if !valid(model) || len(ids) == 0 {
			return fmt.Errorf("invalid model protocol declaration for %q", model)
		}

		if err := validate(ids); err != nil {
			return fmt.Errorf("model %q: %w", model, err)
		}
	}

	return nil
}

type ConfigSnapshot struct {
	APIKeys  map[string]APIKey `json:"api_keys,omitempty"`
	byHash   map[string]*APIKey
	Kong     string                 `json:"kong"`
	Routes   map[string]Route       `json:"routes"` // client-facing /workspace/{ws}/{type}/{name}
	Policies map[string]PolicyChain `json:"policies,omitempty"`
}

type Store struct {
	snapshot atomic.Pointer[ConfigSnapshot]
	quota    atomic.Pointer[QuotaTable]
}

func (s *Store) Config() *ConfigSnapshot { return s.snapshot.Load() }
func normalizeRoute(r Route) (Route, error) {
	if r.RoutingLogic == "" {
		r.RoutingLogic = "roundrobin"
	}

	if err := r.ValidateProtocols(); err != nil {
		return r, err
	}

	if r.TargetURL != "" && !validBackendURL(r.TargetURL) {
		return r, errors.New("invalid internal endpoint URL")
	}

	for name, p := range r.Upstreams {
		if !validBackendURL(p.URL) {
			return r, fmt.Errorf("invalid URL for upstream %q", name)
		}
	}

	for _, model := range r.ModelRoutes {
		for _, target := range model.Targets {
			if _, ok := r.Upstreams[target.Upstream]; !ok {
				return r, fmt.Errorf("model %q references unknown upstream %q", model.Model, target.Upstream)
			}
		}
	}

	for model, params := range r.ModelDefaults {
		if model == "" {
			return r, errors.New("empty default model key")
		}

		for key, v := range params {
			switch strings.ToLower(key) {
			case "model", "stream", "messages", "input", "stream_options", "conversation", "previous_response_id", "background", "store", "tools":
				return r, fmt.Errorf("reserved model default %q", key)
			}

			if !json.Valid(v) {
				return r, fmt.Errorf("invalid default %q", key)
			}
		}
	}

	return r, nil
}

func isHTTP(scheme string) bool {
	return scheme == "http" || scheme == "https"
}

func validBackendURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && isHTTP(u.Scheme) && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// Clone copies the configuration maps so a source can fold deltas into a private snapshot.
func (c ConfigSnapshot) Clone() ConfigSnapshot {
	c.Routes = maps.Clone(c.Routes)
	c.APIKeys = maps.Clone(c.APIKeys)

	if c.Policies != nil {
		c.Policies = maps.Clone(c.Policies)
		for key, policy := range c.Policies {
			c.Policies[key] = policy.Clone()
		}
	}

	return c
}

// Fold applies a durable change to an owned snapshot. Derived indexes are built at publication.
func (c *ConfigSnapshot) Fold(e event.Event) error {
	switch e.Kind {
	case RouteUpsert, RouteDelete:
		if c.Routes == nil {
			c.Routes = make(map[string]Route)
		}

		if e.Kind == RouteDelete {
			delete(c.Routes, e.Key)
			return nil
		}

		route, ok := e.Value.(Route)
		if !ok {
			return errors.New("expected route")
		}

		route, err := normalizeRoute(route)
		if err != nil {
			return err
		}

		c.Routes[e.Key] = route
	case APIKeyUpsert, APIKeyDelete:
		if c.APIKeys == nil {
			c.APIKeys = make(map[string]APIKey)
		}

		if e.Kind == APIKeyDelete {
			delete(c.APIKeys, e.Key)
			return nil
		}

		key, ok := e.Value.(APIKey)
		if !ok {
			return errors.New("expected API key")
		}

		c.APIKeys[e.Key] = key
	case PolicyUpsert, PolicyDelete:
		if c.Policies == nil {
			c.Policies = make(map[string]PolicyChain)
		}

		if e.Kind == PolicyDelete {
			if !validScope(e.Key) {
				return fmt.Errorf("invalid policy scope %q", e.Key)
			}

			delete(c.Policies, e.Key)

			return nil
		}

		policy, ok := e.Value.(PolicyChain)
		if !ok {
			return errors.New("expected policy")
		}

		if err := ValidatePolicyScope(e.Key, policy); err != nil {
			return err
		}

		c.Policies[e.Key] = policy.Clone()
	default:
		return fmt.Errorf("unknown config event %q", e.Kind)
	}

	return nil
}

// Apply takes ownership of config payloads. A rejected event never replaces the live snapshot.
func (s *Store) Apply(e event.Event) error {
	var next ConfigSnapshot

	if e.Kind == ConfigReplace {
		cfg, ok := e.Value.(ConfigSnapshot)
		if !ok {
			return errors.New("expected config snapshot")
		}

		if cfg.Kong == "" {
			cfg.Kong = "http://kong:8000"
		}

		u, err := url.Parse(cfg.Kong)
		if err != nil || u.Host == "" || !isHTTP(u.Scheme) || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("invalid Kong URL")
		}

		cfg.Kong = strings.TrimRight(cfg.Kong, "/")
		cfg = cfg.Clone()

		for k, r := range cfg.Routes {
			r, err = normalizeRoute(r)
			if err != nil {
				return err
			}

			cfg.Routes[k] = r
		}

		for key, policy := range cfg.Policies {
			if err := ValidatePolicyScope(key, policy); err != nil {
				return err
			}
		}

		next = cfg
	} else {
		cur := s.Config()
		if cur == nil {
			return errors.New("missing initial config")
		}

		// Published snapshots are immutable. Copy only the map Fold will change.
		next = *cur

		switch e.Kind {
		case RouteUpsert, RouteDelete:
			next.Routes = maps.Clone(cur.Routes)
		case PolicyUpsert, PolicyDelete:
			next.Policies = maps.Clone(cur.Policies)
		case APIKeyUpsert, APIKeyDelete:
			next.APIKeys = maps.Clone(cur.APIKeys)
		}

		if err := next.Fold(e); err != nil {
			return err
		}
	}

	if e.Kind == ConfigReplace || e.Kind == APIKeyUpsert || e.Kind == APIKeyDelete {
		if err := next.indexKeys(); err != nil {
			return err
		}
	}

	s.snapshot.Store(&next)

	return nil
}
