package gateway

import (
	"context"
	"errors"
	"fmt"
	"time"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type ResourceTranslator interface {
	Translate(context.Context) ([]event.Event, error)
}

// Append commits a batch in order and returns its last revision.
type DeltaWriter interface {
	Append(context.Context, []event.Event) (rev int64, err error)
}

var ErrDeltaPersist = errors.New("persist gateway delta")

type EndpointRouteTranslator struct {
	Target *endpointTarget
}

type ExternalEndpointRouteTranslator struct {
	Compiled *compiledExternalEndpoint
}

func (t EndpointRouteTranslator) Translate(_ context.Context) ([]event.Event, error) {
	input := t.Target
	if input == nil || input.endpoint == nil || input.endpoint.Metadata == nil || input.endpoint.Spec == nil {
		return nil, errors.New("invalid endpoint target")
	}

	key := EndpointRoutePath(input.endpoint)
	route := state.Route{SupportedProtocols: input.protocols}

	return []event.Event{state.RouteUpsertEvent(key, route)}, nil
}

func (t ExternalEndpointRouteTranslator) Translate(_ context.Context) ([]event.Event, error) {
	input := t.Compiled
	if input == nil || input.endpoint == nil || input.endpoint.Metadata == nil {
		return nil, errors.New("invalid compiled external endpoint")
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

func (k *Kong) translate(t ResourceTranslator) ([]event.Event, error) {
	if k.deltas == nil {
		return nil, nil
	}

	return t.Translate(context.Background())
}

func (k *Kong) appendDeltas(events []event.Event) error {
	if k.deltas == nil || len(events) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := k.deltas.Append(ctx, events)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrDeltaPersist, err)
	}

	return nil
}
