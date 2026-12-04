package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/internal/util"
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

type EndpointRouteTranslator struct{ address *util.URLComponents }
type ExternalEndpointRouteTranslator struct {
	providers []resolvedUpstream
	models    []state.ModelRoute
}

func serveAddress(scheme, host string, port int, path string) string {
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port)) + path
}

func compileExternal(store storage.Storage, ee *v1.ExternalEndpoint) (ExternalEndpointRouteTranslator, []v1.ExternalEndpointUpstreamStatus, error) {
	var plan ExternalEndpointRouteTranslator
	if ee == nil || ee.Metadata == nil || ee.Spec == nil || len(ee.Spec.Upstreams) == 0 {
		return plan, nil, fmt.Errorf("external endpoint has no upstreams configured")
	}

	resolved := resolveExternalEndpointUpstreams(store, ee)
	statuses := externalEndpointUpstreamStatuses(ee, resolved)
	models, err := compileExternalEndpointModelRoutes(ee, resolved)

	if err != nil {
		return plan, statuses, err
	}

	plan.models, plan.providers = models, resolved

	return plan, statuses, nil
}

func (EndpointRouteTranslator) Kind() string         { return "Endpoint" }
func (ExternalEndpointRouteTranslator) Kind() string { return "ExternalEndpoint" }

func (t EndpointRouteTranslator) Translate(_ context.Context, ch ResourceChange) ([]event.Event, error) {
	if ch.Object == nil {
		return []event.Event{state.RouteDeleteEvent(ch.Key)}, nil
	}

	ep, ok := ch.Object.(*v1.Endpoint)
	if !ok || ep == nil || ep.Metadata == nil || ep.Spec == nil {
		return nil, fmt.Errorf("invalid Endpoint in route change %q", ch.Key)
	}

	scheduler, _ := ep.Spec.DeploymentOptions["scheduler"].(map[string]any)
	logic, _ := scheduler["type"].(string)

	route := state.Route{RoutingLogic: logic, Workspace: ep.Metadata.Workspace, EndpointName: ep.Metadata.Name, EndpointType: endpointTypeInternal}
	if a := t.address; a != nil && isEndpointRoutable(ep) {
		route.TargetURL = serveAddress(a.Scheme, a.Host, a.Port, a.Path)
	}

	return []event.Event{state.RouteUpsertEvent(getEndpointRoutePath(ep), route)}, nil
}

func (t ExternalEndpointRouteTranslator) Translate(_ context.Context, ch ResourceChange) ([]event.Event, error) {
	if ch.Object == nil {
		return []event.Event{state.RouteDeleteEvent(ch.Key)}, nil
	}

	ee, ok := ch.Object.(*v1.ExternalEndpoint)
	if !ok || ee == nil || ee.Metadata == nil {
		return nil, fmt.Errorf("invalid ExternalEndpoint in route change %q", ch.Key)
	}

	key := getExternalEndpointRoutePath(ee)
	route := state.Route{Workspace: ee.Metadata.Workspace, EndpointName: ee.Metadata.Name, EndpointType: endpointTypeExternal,
		ModelRoutes: t.models, UpstreamProtocol: ee.Metadata.Annotations[upstreamProtocolAnnotation]}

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

	var protocols map[string]string
	if raw, ok := ee.Metadata.Annotations["neutree.ai/upstream-protocols"]; ok {
		if err := json.Unmarshal([]byte(raw), &protocols); err != nil || protocols == nil {
			return nil, fmt.Errorf("invalid upstream-protocols annotation")
		}

		if err := (state.Route{ModelProtocols: protocols}).ValidateProtocols(); err != nil {
			return nil, err
		}
	}

	for _, r := range t.providers {
		name := r.entry.Name
		id := protocols[name]
		delete(protocols, name)

		if r.err != nil {
			continue
		}

		if route.Upstreams == nil {
			route.Upstreams = make(map[string]state.Upstream)
		}

		u := state.Upstream{Name: name, Internal: r.internal, URL: serveAddress(r.scheme, r.host, r.port, r.path), UpstreamProtocol: id}
		if !r.internal && r.entry.Auth != nil {
			u.AuthHeader = r.entry.Auth.AuthHeaderValue()
		}

		route.Upstreams[u.Name] = u
	}

	for name := range protocols {
		return nil, fmt.Errorf("upstream-protocols references unknown provider %q", name)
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

	return appendDeltas(k.deltas, events)
}

func appendDeltas(writer DeltaWriter, events []event.Event) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := writer.Append(ctx, events)

	return err
}
