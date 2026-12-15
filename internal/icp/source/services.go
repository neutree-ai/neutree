package source

import (
	"context"
	"fmt"
	"sync/atomic"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	typed "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/router"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type K8sServiceSource struct {
	Services typed.ServiceInterface
	Selector string
	Pickers  router.Registry
	Ready    atomic.Bool
}

func (*K8sServiceSource) Name() string { return "k8s-services" }

func (s *K8sServiceSource) binding(svc *core.Service) state.RouteBinding {
	invalid := state.RouteBinding{Mode: state.Invalid}
	if svc.DeletionTimestamp != nil || svc.Spec.Type == core.ServiceTypeExternalName ||
		svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == core.ClusterIPNone {
		return invalid
	}

	route := state.RouteBinding{
		Mode:         state.RouteMode(svc.Labels["neutree.ai/route-mode"]),
		RoutingLogic: svc.Annotations["neutree.ai/routing-logic"],
	}
	if route.RoutingLogic != "" && s.Pickers[route.RoutingLogic] == nil {
		return invalid
	}

	switch route.Mode {
	case state.Direct, state.Passthrough, state.Delegate:
	default:
		return invalid
	}

	name := svc.Annotations["neutree.ai/route-port"]
	for _, p := range svc.Spec.Ports {
		if name != "" && p.Name == name && (p.Protocol == "" || p.Protocol == core.ProtocolTCP) && p.Port > 0 && p.Port <= 65535 {
			if route.Mode == state.Delegate {
				route.DelegateURL = fmt.Sprintf("http://%s.%s.svc:%d", svc.Name, svc.Namespace, p.Port)
			}

			return route
		}
	}

	return invalid
}

func service(obj any) (*core.Service, string) {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}

	svc, ok := obj.(*core.Service)
	if !ok || svc.Labels["workspace"] == "" || svc.Labels["endpoint"] == "" {
		return nil, ""
	}

	return svc, svc.Labels["workspace"] + "/" + svc.Labels["endpoint"]
}

func (s *K8sServiceSource) Run(ctx context.Context, emit event.Emit) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	lw := &cache.ListWatch{
		ListFunc: func(o meta.ListOptions) (runtime.Object, error) {
			o.LabelSelector = s.Selector
			return s.Services.List(ctx, o)
		},
		WatchFunc: func(o meta.ListOptions) (watch.Interface, error) {
			o.LabelSelector = s.Selector
			return s.Services.Watch(ctx, o)
		},
	}

	informer := cache.NewSharedInformer(lw, &core.Service{}, 0)

	// One serial listener owns the candidates. A same-name replacement may
	// arrive as an update with a new UID.
	owners := make(map[string]map[types.UID]state.RouteBinding)
	publish := func(key string) {
		var binding state.RouteBinding

		switch len(owners[key]) {
		case 0:
			delete(owners, key)
		case 1:
			for _, route := range owners[key] {
				binding = route
			}
		default:
			binding.Mode = state.Invalid
		}

		if err := emit(ctx, event.Event{Kind: state.ServiceRoute, Key: key, Value: binding}); err != nil {
			cancel(err)
		}
	}

	update := func(old, current any) {
		previous, before := service(old)
		svc, after := service(current)

		if previous != nil {
			delete(owners[before], previous.UID)

			if before != after {
				publish(before)
			}
		}

		if svc != nil {
			if owners[after] == nil {
				owners[after] = make(map[types.UID]state.RouteBinding)
			}

			owners[after][svc.UID] = s.binding(svc)

			publish(after)
		}
	}

	handler, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { update(nil, obj) },
		UpdateFunc: update,
		DeleteFunc: func(obj any) { update(obj, nil) },
	})
	if err != nil {
		return err
	}

	go informer.Run(ctx.Done())

	if cache.WaitForCacheSync(ctx.Done(), handler.HasSynced) {
		s.Ready.Store(true)
		<-ctx.Done()
	}

	return context.Cause(ctx)
}
