// Package delta defines the durable representation of gateway configuration events.
package delta

import (
	"encoding/json"
	"fmt"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	Channel    = "neutree_icp_delta"
	configLane = "config"
	quotaLane  = "quota"
)

type Record struct {
	Rev     int64
	Lane    string
	Kind    event.Kind
	Key     string
	Payload json.RawMessage
}

func FromEvent(e event.Event) (Record, error) {
	r := Record{Key: e.Key, Kind: e.Kind}
	var valid bool

	switch e.Kind {
	case state.RouteUpsert:
		r.Lane = configLane
		_, valid = e.Value.(state.Route)
		valid = valid && e.Lane == event.LaneConfig
	case state.APIKeyUpsert:
		r.Lane = configLane
		k, ok := e.Value.(state.APIKey)
		valid = ok && k.ValidFor(e.Key) && e.Lane == event.LaneConfig
	case state.RouteDelete, state.APIKeyDelete:
		r.Lane = configLane
		valid = e.Value == nil && e.Lane == event.LaneConfig
	case state.QuotaLevel:
		r.Lane = quotaLane
		_, valid = e.Value.(int64)
		valid = valid && e.Lane == event.LaneQuota
	}

	if !valid {
		return r, fmt.Errorf("invalid configuration event %q for %q", e.Kind, e.Key)
	}

	if e.Value != nil {
		b, err := json.Marshal(e.Value)
		r.Payload = b

		return r, err
	}

	return r, nil
}

func (r Record) Event() (event.Event, error) {
	var e event.Event

	switch {
	case r.Lane == configLane && r.Kind == state.RouteUpsert:
		var route *state.Route
		if err := json.Unmarshal(r.Payload, &route); err != nil {
			return e, err
		}

		if route == nil {
			return e, fmt.Errorf("missing route for %q", r.Key)
		}

		e = state.RouteUpsertEvent(r.Key, *route)
	case r.Lane == configLane && r.Kind == state.APIKeyUpsert:
		var k state.APIKey
		if json.Unmarshal(r.Payload, &k) != nil || !k.ValidFor(r.Key) {
			return e, fmt.Errorf("invalid API key delta")
		}

		e = state.APIKeyUpsertEvent(r.Key, k)
	case r.Lane == configLane && r.Kind == state.APIKeyDelete:
		e = state.APIKeyDeleteEvent(r.Key)
	case r.Lane == configLane && r.Kind == state.RouteDelete:
		e = state.RouteDeleteEvent(r.Key)
	case r.Lane == quotaLane && r.Kind == state.QuotaLevel:
		var level *int64
		if err := json.Unmarshal(r.Payload, &level); err != nil {
			return e, err
		}

		if level == nil {
			return e, fmt.Errorf("missing quota for %q", r.Key)
		}

		e = state.QuotaLevelEvent(r.Key, *level)
	default:
		return e, fmt.Errorf("unknown configuration event %q in lane %q", r.Kind, r.Lane)
	}

	e.Rev = r.Rev

	return e, nil
}
