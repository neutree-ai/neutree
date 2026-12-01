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

// PGDeltaSource replays committed deltas in revision order within each lane.
// ConfigReplace carries ConfigSnapshot. RouteUpsert carries Route, RouteDelete
// only its key. QuotaLevel carries the absolute int64 balance for the key.
// Publishing configuration and admission for Kong are independent in stage 1.
const (
	ConfigReplace event.Kind = "config.snapshot"
	RouteUpsert   event.Kind = "route.upsert"
	RouteDelete   event.Kind = "route.delete"
	QuotaLevel    event.Kind = "quota.level"
)

func ConfigReplaceEvent(cfg ConfigSnapshot) event.Event {
	return event.Event{Lane: event.LaneConfig, Kind: ConfigReplace, Value: cfg}
}

func RouteUpsertEvent(key string, route Route) event.Event {
	return event.Event{Lane: event.LaneConfig, Kind: RouteUpsert, Key: key, Value: route}
}

func RouteDeleteEvent(key string) event.Event {
	return event.Event{Lane: event.LaneConfig, Kind: RouteDelete, Key: key}
}

func QuotaLevelEvent(key string, level int64) event.Event {
	return event.Event{Lane: event.LaneQuota, Kind: QuotaLevel, Key: key, Value: level}
}

type Upstream struct {
	Name             string `json:"name"`
	URL              string `json:"url"`
	Internal         bool   `json:"internal,omitempty"`
	AuthHeader       string `json:"auth_header,omitempty"`
	UpstreamProtocol string `json:"upstream_protocol,omitempty"`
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
	Workspace        string                                `json:"workspace,omitempty"`
	EndpointType     string                                `json:"endpoint_type,omitempty"`
	EndpointName     string                                `json:"endpoint_name,omitempty"`
	TargetURL        string                                `json:"target_url,omitempty"`
	Upstreams        map[string]Upstream                   `json:"upstreams,omitempty"`
	ModelRoutes      []ModelRoute                          `json:"model_routes,omitempty"`
	UpstreamProtocol string                                `json:"upstream_protocol,omitempty"`
	ModelProtocols   map[string]string                     `json:"model_protocols,omitempty"`
	RoutingLogic     string                                `json:"routing_logic"`
	ModelDefaults    map[string]map[string]json.RawMessage `json:"model_defaults"`
}

func (r Route) ProtocolFor(model string) string {
	if id := r.ModelProtocols[model]; id != "" {
		return id
	}

	return r.UpstreamProtocol
}

// ValidateProtocols checks the route and model protocol declarations before publication.
func (r Route) ValidateProtocols() error {
	valid := func(s string) bool { return strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0 }
	if !valid(r.UpstreamProtocol) {
		return fmt.Errorf("invalid upstream protocol %q", r.UpstreamProtocol)
	}

	for model, id := range r.ModelProtocols {
		if model == "" || !valid(model) || id == "" || !valid(id) {
			return fmt.Errorf("invalid model protocol %q: %q", model, id)
		}
	}

	return nil
}

type ConfigSnapshot struct {
	APIKeys map[string]APIKey `json:"api_keys,omitempty"`
	byHash  map[string]*APIKey
	Kong    string           `json:"kong"`
	Routes  map[string]Route `json:"routes"`           // client-facing /workspace/{ws}/{type}/{name}
	Quotas  map[string]int64 `json:"quotas,omitempty"` // bootstrap balances, consumed on publication
}

type Store struct {
	quota    atomic.Pointer[QuotaTable]
	snapshot atomic.Pointer[ConfigSnapshot]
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

func validBackendURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// Apply takes ownership of config payloads. A rejected event never replaces the live snapshot.
func (s *Store) Apply(e event.Event) error {
	var next ConfigSnapshot
	if cur := s.Config(); cur != nil {
		next = *cur
	}

	switch e.Kind {
	case ConfigReplace:
		cfg, ok := e.Value.(ConfigSnapshot)
		if !ok {
			return errors.New("expected config snapshot")
		}

		if cfg.Kong == "" {
			cfg.Kong = "http://kong:8000"
		}

		u, err := url.Parse(cfg.Kong)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("invalid Kong URL")
		}

		cfg.Kong = strings.TrimRight(cfg.Kong, "/")
		cfg.Routes = maps.Clone(cfg.Routes)

		for k, r := range cfg.Routes {
			r, err = normalizeRoute(r)
			if err != nil {
				return err
			}

			cfg.Routes[k] = r
		}

		cfg.APIKeys = maps.Clone(cfg.APIKeys)
		if err := cfg.indexKeys(); err != nil {
			return err
		}

		levels := make(map[QuotaBucket]int64, len(cfg.Quotas))
		for key, level := range cfg.Quotas {
			levels[QuotaBucket{KeyID: key}] = level
		}

		if err := s.ApplyQuota(QuotaSnapshotEvent(levels)); err != nil {
			return err
		}

		cfg.Quotas = nil
		next = cfg
	case RouteUpsert, RouteDelete:
		if s.Config() == nil {
			return errors.New("missing initial config")
		}

		next.Routes = maps.Clone(next.Routes)
		if e.Kind == RouteDelete {
			delete(next.Routes, e.Key)
		} else {
			r, ok := e.Value.(Route)
			if !ok {
				return errors.New("expected route")
			}

			r, err := normalizeRoute(r)
			if err != nil {
				return err
			}

			if next.Routes == nil {
				next.Routes = make(map[string]Route)
			}

			next.Routes[e.Key] = r
		}
	case APIKeyUpsert, APIKeyDelete:
		if s.Config() == nil {
			return errors.New("missing initial config")
		}

		next.APIKeys = maps.Clone(next.APIKeys)
		if e.Kind == APIKeyDelete {
			delete(next.APIKeys, e.Key)
		} else {
			k, ok := e.Value.(APIKey)
			if !ok {
				return errors.New("expected API key")
			}

			if next.APIKeys == nil {
				next.APIKeys = make(map[string]APIKey)
			}

			next.APIKeys[e.Key] = k
		}

		if err := next.indexKeys(); err != nil {
			return err
		}
	case QuotaLevel, QuotaReplace:
		return s.ApplyQuota(e)
	default:
		return fmt.Errorf("unknown config event %q", e.Kind)
	}

	s.snapshot.Store(&next)

	return nil
}
