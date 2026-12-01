package gateway

import (
	"context"
	"fmt"
	"time"

	v1 "github.com/neutree-ai/neutree/api/v1"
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
	key := getEndpointRoutePath(ep)
	scheduler, _ := ep.Spec.DeploymentOptions["scheduler"].(map[string]any)
	logic, _ := scheduler["type"].(string)
	route := state.Route{RoutingLogic: logic, SupportedProtocols: input.protocols}

	if err := v1.ValidateSupportedProtocols(route.SupportedProtocols); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}

	if err := route.ValidateProtocols(); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}

	return []event.Event{state.RouteUpsertEvent(key, route)}, nil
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

	for model, ids := range input.modelProtocols {
		if err := v1.ValidateSupportedProtocols(ids); err != nil {
			return nil, fmt.Errorf("%s model %q: %w", key, model, err)
		}
	}

	if err := route.ValidateProtocols(); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}

	return []event.Event{state.RouteUpsertEvent(key, route)}, nil
}

func (k *Kong) translate(t ResourceTranslator, change ResourceChange) ([]event.Event, error) {
	if k.deltas == nil {
		return nil, nil
	}

	return t.Translate(context.Background(), change)
}

func (k *Kong) appendDeltas(events []event.Event) error {
	if len(events) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := k.deltas.Append(ctx, events)

	return err
}
