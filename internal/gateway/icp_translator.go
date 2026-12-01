package gateway

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/pkg/storage"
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

func serveAddress(scheme, host string, port int, path string) string {
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port)) + path
}

func compileExternal(store storage.Storage, ee *v1.ExternalEndpoint, kongMode bool) (*compiledExternalEndpoint, []v1.ExternalEndpointUpstreamStatus, error) {
	if ee == nil || ee.Metadata == nil || ee.Spec == nil || len(ee.Spec.Upstreams) == 0 {
		return nil, nil, fmt.Errorf("external endpoint has no upstreams configured")
	}

	resolved := resolveExternalEndpointUpstreams(store, ee)
	statuses := externalEndpointUpstreamStatuses(ee, resolved)
	plan, err := compileExternalEndpointModelRoutes(ee, resolved, kongMode)

	return plan, statuses, err
}

func (EndpointRouteTranslator) Kind() string         { return "Endpoint" }
func (ExternalEndpointRouteTranslator) Kind() string { return "ExternalEndpoint" }

func (t EndpointRouteTranslator) Translate(_ context.Context, ch ResourceChange) ([]event.Event, error) {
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
	route := state.Route{RoutingLogic: logic, SupportedProtocols: input.protocols,
		Workspace: ep.Metadata.Workspace, EndpointName: ep.Metadata.Name, EndpointType: endpointTypeInternal}

	if a := input.address; a != nil && isEndpointRoutable(ep) {
		route.TargetURL = serveAddress(a.Scheme, a.Host, a.Port, a.Path)
	}

	if err := v1.ValidateSupportedProtocols(route.SupportedProtocols); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}

	if err := route.ValidateProtocols(); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}

	return []event.Event{state.RouteUpsertEvent(key, route)}, nil
}

func (t ExternalEndpointRouteTranslator) Translate(_ context.Context, ch ResourceChange) ([]event.Event, error) {
	if ch.Object == nil {
		return []event.Event{state.RouteDeleteEvent(ch.Key)}, nil
	}

	input, ok := ch.Object.(*compiledExternalEndpoint)
	if !ok || input == nil || input.endpoint == nil || input.endpoint.Metadata == nil {
		return nil, fmt.Errorf("invalid ExternalEndpoint in route change %q", ch.Key)
	}

	key := getExternalEndpointRoutePath(input.endpoint)
	route := state.Route{ModelProtocols: input.modelProtocols, ModelRoutes: input.models,
		Workspace: input.endpoint.Metadata.Workspace, EndpointName: input.endpoint.Metadata.Name, EndpointType: endpointTypeExternal}

	for model, ids := range input.modelProtocols {
		if err := v1.ValidateSupportedProtocols(ids); err != nil {
			return nil, fmt.Errorf("%s model %q: %w", key, model, err)
		}
	}

	if err := route.ValidateProtocols(); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}

	for _, r := range input.providers {
		if r.err != nil {
			continue
		}

		if route.Upstreams == nil {
			route.Upstreams = make(map[string]state.Upstream)
		}

		if err := v1.ValidateSupportedProtocols(r.protocols); err != nil {
			return nil, fmt.Errorf("%s upstream %q: %w", key, r.entry.Name, err)
		}

		u := state.Upstream{Name: r.entry.Name, Internal: r.internal, URL: serveAddress(r.scheme, r.host, r.port, r.path), SupportedProtocols: r.protocols}
		if !r.internal && r.entry.Auth != nil {
			u.AuthHeader = r.entry.Auth.AuthHeaderValue()
		}

		route.Upstreams[u.Name] = u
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

	return appendDeltas(k.deltas, events)
}

func appendDeltas(writer DeltaWriter, events []event.Event) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := writer.Append(ctx, events)

	return err
}
