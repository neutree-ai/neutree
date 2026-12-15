package source

import (
	"context"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/typed/core/v1/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/neutree-ai/neutree/internal/icp/event"
	"github.com/neutree-ai/neutree/internal/icp/router"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func routeService() *core.Service {
	return &core.Service{
		ObjectMeta: meta.ObjectMeta{Name: "pool", Namespace: "ns", UID: "first",
			Labels:      map[string]string{"workspace": "ws", "endpoint": "ep", "neutree.ai/route-mode": "delegate"},
			Annotations: map[string]string{"neutree.ai/route-port": "http"}},
		Spec: core.ServiceSpec{ClusterIP: "192.0.2.1", Ports: []core.ServicePort{{Name: "http", Port: 8081, Protocol: core.ProtocolTCP}}},
	}
}

func TestInvalidService(t *testing.T) {
	source := K8sServiceSource{Pickers: router.NewRegistry()}
	for name, edit := range map[string]func(*core.Service){
		"external":     func(s *core.Service) { s.Spec.Type = core.ServiceTypeExternalName },
		"headless":     func(s *core.Service) { s.Spec.ClusterIP = core.ClusterIPNone },
		"pending":      func(s *core.Service) { s.Spec.ClusterIP = "" },
		"unknown mode": func(s *core.Service) { s.Labels["neutree.ai/route-mode"] = "other" },
		"unknown policy": func(s *core.Service) {
			s.Labels["neutree.ai/route-mode"] = "direct"
			s.Annotations["neutree.ai/routing-logic"] = "unknown"
		},
		"missing port": func(s *core.Service) { s.Spec.Ports[0].Name = "grpc" },
		"udp":          func(s *core.Service) { s.Spec.Ports[0].Protocol = core.ProtocolUDP },
	} {
		t.Run(name, func(t *testing.T) {
			svc := routeService()
			edit(svc)
			if source.binding(svc).Mode != state.Invalid {
				t.Fatal("accepted invalid route")
			}
		})
	}
}

func TestServiceWatchConflictAndRelabel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := &fake.FakeCoreV1{Fake: &clienttesting.Fake{}}
	stream := watch.NewRaceFreeFake()
	client.AddReactor("list", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &core.ServiceList{Items: []core.Service{*routeService()}}, nil
	})
	client.AddWatchReactor("services", func(clienttesting.Action) (bool, watch.Interface, error) { return true, stream, nil })
	src := K8sServiceSource{Services: client.Services("ns"), Pickers: router.NewRegistry()}
	table := state.NewRuntime(0)
	table.EnableServiceRoutes()
	events := make(chan string, 12)
	go src.Run(ctx, func(_ context.Context, e event.Event) error {
		table.Apply(e)
		events <- e.Key
		return nil
	})
	check := func(key string, mode state.RouteMode) {
		t.Helper()
		select {
		case got := <-events:
			route := table.View(key, time.Now()).Binding
			if got != key || route.Mode != mode || mode == state.Delegate && route.DelegateURL != "http://pool.ns.svc:8081" {
				t.Fatalf("expected %s %q, got %s %+v", key, mode, got, route)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	check("ws/ep", state.Delegate)
	replacement := routeService()
	replacement.UID = "replacement"
	stream.Modify(replacement)
	check("ws/ep", state.Delegate)
	other := routeService()
	other.Name, other.UID = "other", "second"
	stream.Add(other)
	check("ws/ep", state.Invalid)
	moved := other.DeepCopy()
	moved.Labels["endpoint"] = "new"
	moved.Labels["neutree.ai/route-mode"] = "direct"
	stream.Modify(moved)
	check("ws/ep", state.Delegate)
	check("ws/new", state.Direct)
	stream.Delete(moved)
	check("ws/new", "")
}
