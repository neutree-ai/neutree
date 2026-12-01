package gateway

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	v1 "github.com/neutree-ai/neutree/api/v1"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

// Both the Kong plugin and the ICP translator consume this compilation.
type compiledExternalEndpoint struct {
	endpoint       *v1.ExternalEndpoint
	models         []state.ModelRoute
	providers      []resolvedUpstream
	modelProtocols map[string][]string
	modelDefaults  map[string]map[string]json.RawMessage
}

// compileExternalEndpointModelRoutes resolves the provider references in the
// control-plane model route spec into the self-contained target records the
// gateway plugin needs at request time.
func compileExternalEndpointModelRoutes(ee *v1.ExternalEndpoint, resolved []resolvedUpstream, kongMode bool) (*compiledExternalEndpoint, error) {
	modelRoutes := ee.Spec.ModelRoutes
	if len(modelRoutes) == 0 {
		modelRoutes = mappedModelRoutes(resolved)
	}

	providers := make(map[string]resolvedUpstream, len(resolved))

	for _, provider := range resolved {
		if provider.entry.Name != "" {
			if _, exists := providers[provider.entry.Name]; exists {
				return nil, fmt.Errorf("duplicate upstream name %q", provider.entry.Name)
			}

			providers[provider.entry.Name] = provider
		}
	}

	seenModels := make(map[string]struct{}, len(modelRoutes))
	routes := make([]state.ModelRoute, 0, len(modelRoutes))

	modelProtocols := make(map[string][]string)
	var modelDefaults map[string]map[string]json.RawMessage

	for _, route := range modelRoutes {
		if route.Model == "" {
			return nil, fmt.Errorf("model route model must not be empty")
		}

		if _, exists := seenModels[route.Model]; exists {
			return nil, fmt.Errorf("duplicate model route %q", route.Model)
		}

		seenModels[route.Model] = struct{}{}

		if len(route.Targets) == 0 {
			return nil, fmt.Errorf("model route %q must have at least one target", route.Model)
		}

		if route.MaxAttempts < 0 {
			return nil, fmt.Errorf("model route %q max_attempts must not be negative", route.Model)
		}

		for _, condition := range route.RetryableConditions {
			switch condition {
			case "timeout", "http_429", "http_502", "http_503", "http_504":
			default:
				return nil, fmt.Errorf("model route %q has unknown retry condition %q", route.Model, condition)
			}
		}

		targets := make([]state.ModelTarget, 0, len(route.Targets))
		hasPositiveWeight := false

		for _, target := range route.Targets {
			if target.Upstream == "" {
				return nil, fmt.Errorf("model route %q target upstream must not be empty", route.Model)
			}

			provider, ok := providers[target.Upstream]

			if !ok {
				return nil, fmt.Errorf("model route %q references unknown upstream %q", route.Model, target.Upstream)
			}

			weight := 1
			if target.Weight != nil {
				weight = *target.Weight
			}

			if weight > 0 {
				hasPositiveWeight = true
			}

			if target.UpstreamModel == "" {
				return nil, fmt.Errorf("model route %q target upstream_model must not be empty", route.Model)
			}

			if target.Priority < 0 || target.MaxInflightRequests < 0 ||
				weight < 0 {
				return nil, fmt.Errorf("model route %q target %q has a negative routing value", route.Model, target.Upstream)
			}

			if weight == 0 || provider.err != nil {
				continue
			}

			compiled := state.ModelTarget{Upstream: target.Upstream, UpstreamModel: target.UpstreamModel,
				Priority: target.Priority, Weight: weight, MaxInflightRequests: target.MaxInflightRequests}

			targets = append(targets, compiled)
		}

		if !hasPositiveWeight {
			return nil, fmt.Errorf("model route %q must have at least one target with a positive weight", route.Model)
		}

		if kongMode {
			ids, err := commonModelProtocols(route.Model, slices.Clone(targets), providers)
			if err != nil {
				return nil, err
			}

			if len(ids) > 0 {
				modelProtocols[route.Model] = ids
			}
		}

		if err := addModelRouteDefaults(route, &modelDefaults); err != nil {
			return nil, err
		}

		routes = append(routes, state.ModelRoute{
			Model: route.Model, RetryableConditions: route.RetryableConditions, MaxAttempts: route.MaxAttempts, Targets: targets,
		})
	}

	return &compiledExternalEndpoint{
		endpoint:       ee,
		models:         routes,
		providers:      resolved,
		modelProtocols: modelProtocols,
		modelDefaults:  modelDefaults,
	}, nil
}

// Preserve model_mapping provider order, including models with no available provider.
func mappedModelRoutes(resolved []resolvedUpstream) []v1.ExternalEndpointModelRoute {
	byModel := make(map[string][]v1.ExternalEndpointModelRouteTarget)

	for i, provider := range resolved {
		for model, upstreamModel := range provider.entry.ModelMapping {
			byModel[model] = append(byModel[model], v1.ExternalEndpointModelRouteTarget{
				Upstream: provider.entry.Name, UpstreamModel: upstreamModel, Priority: i,
			})
		}
	}

	modelRoutes := make([]v1.ExternalEndpointModelRoute, 0, len(byModel))
	for model, targets := range byModel {
		modelRoutes = append(modelRoutes, v1.ExternalEndpointModelRoute{Model: model, Targets: targets})
	}

	sort.Slice(modelRoutes, func(i, j int) bool { return modelRoutes[i].Model < modelRoutes[j].Model })

	return modelRoutes
}

func addModelRouteDefaults(route v1.ExternalEndpointModelRoute, dest *map[string]map[string]json.RawMessage) error {
	if len(route.DefaultParameters) == 0 {
		return nil
	}

	if err := v1.ValidateModelDefaultParameters(route.DefaultParameters); err != nil {
		return fmt.Errorf("model route %q default_parameters: %w", route.Model, err)
	}

	if *dest == nil {
		*dest = make(map[string]map[string]json.RawMessage)
	}

	(*dest)[route.Model] = route.DefaultParameters

	return nil
}

// Kong may pick any ready, positive-weight target, including a lower-priority
// fallback. Retain the first preferred target's ordering for the common wires.
func commonModelProtocols(model string, targets []state.ModelTarget, providers map[string]resolvedUpstream) ([]string, error) {
	if len(targets) == 0 {
		return nil, nil
	}

	slices.SortStableFunc(targets, func(a, b state.ModelTarget) int {
		return cmp.Compare(a.Priority, b.Priority)
	})

	first := targets[0].Upstream
	common := slices.Clone(providers[first].protocols)

	for _, target := range targets[1:] {
		ids := providers[target.Upstream].protocols
		// A pool of non-conversational endpoints has no conversation route.
		if len(common) == 0 && len(ids) == 0 {
			continue
		}

		common = slices.DeleteFunc(common, func(id string) bool { return !slices.Contains(ids, id) })
		if len(common) == 0 {
			return nil, fmt.Errorf("model %q: incompatible protocols across upstreams (preferred %q, conflict at %q)", model, first, target.Upstream)
		}
	}

	return common, nil
}
