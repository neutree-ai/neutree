package gateway

import (
	"context"
	"fmt"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

// Key is the full decoded gateway route path. Deletes have no Object.
type ResourceChange struct {
	Kind, Key string
	Object    any
}

type ResourceTranslator interface {
	Kind() string
	Translate(context.Context, ResourceChange) ([]event.Event, error)
}

// Append commits a batch in order and returns its last revision.
type DeltaWriter interface {
	Append(context.Context, []event.Event) (rev int64, err error)
}

type EndpointRouteTranslator struct{}
type ExternalEndpointRouteTranslator struct{}

func (EndpointRouteTranslator) Kind() string         { return "Endpoint" }
func (ExternalEndpointRouteTranslator) Kind() string { return "ExternalEndpoint" }

func (EndpointRouteTranslator) Translate(_ context.Context, ch ResourceChange) ([]event.Event, error) {
	if ch.Object == nil {
		return []event.Event{state.RouteDeleteEvent(ch.Key)}, nil
	}

	input, ok := ch.Object.(*endpointTarget)
	if !ok || input == nil || input.endpoint == nil || input.endpoint.Metadata == nil || input.endpoint.Spec == nil {
		return nil, fmt.Errorf("invalid Endpoint in route change %q", ch.Key)
	}

	ep := input.endpoint
	scheduler, _ := ep.Spec.DeploymentOptions["scheduler"].(map[string]any)
	logic, _ := scheduler["type"].(string)

	return []event.Event{state.RouteUpsertEvent(getEndpointRoutePath(ep), state.Route{RoutingLogic: logic, SupportedProtocols: input.protocols})}, nil
}

func (ExternalEndpointRouteTranslator) Translate(_ context.Context, ch ResourceChange) ([]event.Event, error) {
	if ch.Object == nil {
		return []event.Event{state.RouteDeleteEvent(ch.Key)}, nil
	}

	input, ok := ch.Object.(*compiledExternalEndpoint)
	if !ok || input == nil || input.endpoint == nil || input.endpoint.Metadata == nil {
		return nil, fmt.Errorf("invalid ExternalEndpoint in route change %q", ch.Key)
	}

	key := getExternalEndpointRoutePath(input.endpoint)
	route := state.Route{ModelProtocols: input.modelProtocols}

	if err := route.ValidateProtocols(); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}

	return []event.Event{state.RouteUpsertEvent(key, route)}, nil
}
