package gateway

import (
	"context"
	"errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/neutree-ai/neutree/pkg/storage"
)

// The direct gateway publishes resolved routes without provisioning Kong services.
type icpGateway struct {
	store    storage.Storage
	writer   closingDeltaWriter
	proxyURL string
}

func newICP(opts GatewayOptions) (Gateway, error) {
	if opts.PGDSN == "" {
		return nil, errors.New("icp gateway requires a PostgreSQL DSN")
	}

	w, err := NewPGDeltaWriter(opts.PGDSN)
	if err != nil {
		return nil, err
	}

	return &icpGateway{store: opts.Storage, writer: w, proxyURL: opts.ProxyUrl}, nil
}
func (g *icpGateway) Close() error                  { return g.writer.Close() }
func (*icpGateway) Init() error                     { return nil }
func (*icpGateway) SyncCluster(*v1.Cluster) error   { return nil }
func (*icpGateway) DeleteCluster(*v1.Cluster) error { return nil }
func (g *icpGateway) SyncAPIKey(apiKey *v1.ApiKey) error {
	policy, err := compileAPIKey(g.store, apiKey)
	if err != nil {
		return err
	}

	return publishAPIKey(g.writer, apiKey.ID, policy)
}
func (g *icpGateway) DeleteAPIKey(apiKey *v1.ApiKey) error {
	if apiKey == nil || apiKey.ID == "" {
		return errors.New("api key id is required")
	}

	return publishAPIKey(g.writer, apiKey.ID, nil)
}
func (g *icpGateway) GetEndpointServeUrl(ep *v1.Endpoint) (string, error) {
	return g.proxyURL + getEndpointRoutePath(ep), nil
}
func (g *icpGateway) GetExternalEndpointServeUrl(ee *v1.ExternalEndpoint) (string, error) {
	return g.proxyURL + getExternalEndpointRoutePath(ee), nil
}
func (g *icpGateway) SyncEndpoint(ep *v1.Endpoint) error {
	if ep == nil || ep.Metadata == nil || ep.Spec == nil {
		return errors.New("invalid endpoint")
	}

	if !isEndpointRoutable(ep) {
		// A successful sync lets the controller restore Running from workload health.
		// Keep reporting a protocol mismatch until the active endpoint is compatible.
		if ep.Status != nil && ep.Status.Phase == v1.EndpointPhaseFAILED && endpointDesiredActive(ep) {
			if _, err := resolveEndpointTarget(g.store, ep); errors.Is(err, ErrIncompatibleProtocols) {
				return err
			}
		}

		return g.publish(EndpointRouteTranslator{}, &endpointTarget{endpoint: ep})
	}

	target, err := resolveEndpointTarget(g.store, ep)
	if err != nil {
		return err
	}

	return g.publish(EndpointRouteTranslator{}, target)
}
func (g *icpGateway) SyncExternalEndpoint(ee *v1.ExternalEndpoint) ([]v1.ExternalEndpointUpstreamStatus, error) {
	plan, statuses, err := compileExternal(g.store, ee, false)
	if err != nil {
		return statuses, err
	}

	return statuses, g.publish(ExternalEndpointRouteTranslator{}, plan)
}
func (g *icpGateway) publish(t ResourceTranslator, obj any) error {
	es, err := t.Translate(context.Background(), ResourceChange{Object: obj})
	if err != nil {
		return err
	}

	return appendDeltas(g.writer, es)
}
func (g *icpGateway) DeleteEndpoint(ep *v1.Endpoint) error {
	return appendDeltas(g.writer, []event.Event{state.RouteDeleteEvent(getEndpointRoutePath(ep))})
}
func (g *icpGateway) DeleteExternalEndpoint(ee *v1.ExternalEndpoint) error {
	return appendDeltas(g.writer, []event.Event{state.RouteDeleteEvent(getExternalEndpointRoutePath(ee))})
}
