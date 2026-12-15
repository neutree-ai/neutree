// Package delta defines the durable representation of gateway configuration events.
package delta

import (
	"encoding/json"
	"fmt"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	opUpsert       = "upsert"
	opDelete       = "delete"
	Channel        = "neutree_icp_delta"
	routeResource  = "route"
	policyResource = "policy"
	apiKeyResource = "apikey"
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
		r.Resource, r.Op = routeResource, opUpsert
		_, valid = e.Value.(state.Route)
	case state.RouteDelete:
		r.Resource, r.Op = routeResource, opDelete
		valid = e.Value == nil
	case state.APIKeyUpsert:
		r.Resource, r.Op = apiKeyResource, opUpsert
		k, ok := e.Value.(state.APIKey)
		valid = ok && k.ValidFor(e.Key)
	case state.APIKeyDelete:
		r.Resource, r.Op = apiKeyResource, opDelete
		valid = e.Value == nil
	case state.PolicyUpsert:
		r.Resource, r.Op = policyResource, opUpsert
		policy, ok := e.Value.(state.PolicyChain)
		valid = ok

		if ok {
			if err := state.ValidatePolicyScope(e.Key, policy); err != nil {
				return r, err
			}
		}
	case state.PolicyDelete:
		if err := state.ValidatePolicyScope(e.Key, state.PolicyChain{}); err != nil {
			return r, err
		}

		r.Resource, r.Op = policyResource, opDelete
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
	case r.Resource == routeResource && r.Op == opUpsert:
		var route *state.Route
		if err := json.Unmarshal(r.Payload, &route); err != nil {
			return e, err
		}

		if route == nil {
			return e, fmt.Errorf("missing route for %q", r.Key)
		}

		e = state.RouteUpsertEvent(r.Key, *route)
	case r.Resource == routeResource && r.Op == opDelete:
		e = state.RouteDeleteEvent(r.Key)
	case r.Resource == apiKeyResource && r.Op == opUpsert:
		var key state.APIKey
		if err := json.Unmarshal(r.Payload, &key); err != nil || !key.ValidFor(r.Key) {
			return e, fmt.Errorf("invalid API key delta for %q", r.Key)
		}

		e = state.APIKeyUpsertEvent(r.Key, key)
	case r.Resource == apiKeyResource && r.Op == opDelete:
		e = state.APIKeyDeleteEvent(r.Key)
	case r.Resource == policyResource && r.Op == opUpsert:
		var policy *state.PolicyChain
		if err := json.Unmarshal(r.Payload, &policy); err != nil {
			return e, err
		}

		if policy == nil {
			return e, fmt.Errorf("missing policy for %q", r.Key)
		}

		e = state.PolicyUpsertEvent(r.Key, *policy)
	case r.Resource == policyResource && r.Op == opDelete:
		e = state.PolicyDeleteEvent(r.Key)
	default:
		return e, fmt.Errorf("unknown configuration change %q/%q", r.Resource, r.Op)
	}

	e.Rev = r.Rev

	return e, nil
}
