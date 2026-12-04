package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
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

	ep, ok := ch.Object.(*v1.Endpoint)
	if !ok || ep == nil || ep.Metadata == nil || ep.Spec == nil {
		return nil, fmt.Errorf("invalid Endpoint in route change %q", ch.Key)
	}

	scheduler, _ := ep.Spec.DeploymentOptions["scheduler"].(map[string]any)
	logic, _ := scheduler["type"].(string)

	return []event.Event{state.RouteUpsertEvent(getEndpointRoutePath(ep), state.Route{RoutingLogic: logic})}, nil
}

func (ExternalEndpointRouteTranslator) Translate(_ context.Context, ch ResourceChange) ([]event.Event, error) {
	if ch.Object == nil {
		return []event.Event{state.RouteDeleteEvent(ch.Key)}, nil
	}

	ee, ok := ch.Object.(*v1.ExternalEndpoint)
	if !ok || ee == nil || ee.Metadata == nil {
		return nil, fmt.Errorf("invalid ExternalEndpoint in route change %q", ch.Key)
	}

	key := getExternalEndpointRoutePath(ee)
	route := state.Route{UpstreamProtocol: ee.Metadata.Annotations[upstreamProtocolAnnotation]}

	if raw, ok := ee.Metadata.Annotations[modelProtocolsAnnotation]; ok {
		if err := json.Unmarshal([]byte(raw), &route.ModelProtocols); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", key, modelProtocolsAnnotation, err)
		}

		if route.ModelProtocols == nil {
			return nil, fmt.Errorf("%s: %s must be a JSON object", key, modelProtocolsAnnotation)
		}
	}

	if err := route.ValidateProtocols(); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}

	for model := range route.ModelProtocols {
		if !exposesModel(ee.Spec, model) {
			return nil, fmt.Errorf("%s: %s references unknown model %q", key, modelProtocolsAnnotation, model)
		}
	}

	return []event.Event{state.RouteUpsertEvent(key, route)}, nil
}

const (
	modelProtocolsAnnotation   = "neutree.ai/model-protocols"
	upstreamProtocolAnnotation = "neutree.ai/upstream-protocol"
)

// Explicit model routes supersede the provider mappings used by older specs.
func exposesModel(spec *v1.ExternalEndpointSpec, model string) bool {
	if spec == nil {
		return false
	}

	if len(spec.ModelRoutes) > 0 {
		return slices.ContainsFunc(spec.ModelRoutes, func(r v1.ExternalEndpointModelRoute) bool { return r.Model == model })
	}

	return slices.ContainsFunc(spec.Upstreams, func(u v1.ExternalEndpointUpstreamEntry) bool {
		_, ok := u.ModelMapping[model]
		return ok
	})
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
