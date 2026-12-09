// Package delta defines the durable representation of gateway configuration events.
package delta

import (
	"encoding/json"
	"fmt"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	Channel        = "neutree_icp_delta"
	routeResource  = "route"
	apiKeyResource = "apikey"
	upsert         = "upsert"
	remove         = "delete"
)

type Record struct {
	Rev      int64
	Resource string
	Op       string
	Key      string
	Payload  json.RawMessage
}

func FromEvent(e event.Event) (Record, error) {
	r := Record{Key: e.Key}
	var valid bool

	switch e.Kind {
	case state.RouteUpsert:
		r.Resource, r.Op = routeResource, upsert
		_, valid = e.Value.(state.Route)
	case state.APIKeyUpsert:
		r.Resource, r.Op = apiKeyResource, upsert
		k, ok := e.Value.(state.APIKey)
		valid = ok && k.ValidFor(e.Key)
	case state.APIKeyDelete:
		r.Resource, r.Op = apiKeyResource, remove
		valid = e.Value == nil
	case state.RouteDelete:
		r.Resource, r.Op = routeResource, remove
		valid = e.Value == nil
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
	case r.Resource == routeResource && r.Op == upsert:
		var route *state.Route
		if err := json.Unmarshal(r.Payload, &route); err != nil {
			return e, err
		}

		if route == nil {
			return e, fmt.Errorf("missing route for %q", r.Key)
		}

		e = state.RouteUpsertEvent(r.Key, *route)
	case r.Resource == routeResource && r.Op == remove:
		e = state.RouteDeleteEvent(r.Key)
	case r.Resource == apiKeyResource && r.Op == upsert:
		var key state.APIKey
		if err := json.Unmarshal(r.Payload, &key); err != nil || !key.ValidFor(r.Key) {
			return e, fmt.Errorf("invalid API key delta for %q", r.Key)
		}

		e = state.APIKeyUpsertEvent(r.Key, key)
	case r.Resource == apiKeyResource && r.Op == remove:
		e = state.APIKeyDeleteEvent(r.Key)
	default:
		return e, fmt.Errorf("unknown configuration change %q/%q", r.Resource, r.Op)
	}

	e.Rev = r.Rev

	return e, nil
}
