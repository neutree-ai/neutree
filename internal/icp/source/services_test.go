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
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func routeService() *core.Service {
	return &core.Service{
		ObjectMeta: meta.ObjectMeta{Name: "pool", Namespace: "ns", UID: "first",
			Labels:      map[string]string{"workspace": "ws", "endpoint": "ep", "neutree.ai/delegate": "true"},
			Annotations: map[string]string{"neutree.ai/route-port": "http"}},
		Spec: core.ServiceSpec{ClusterIP: "192.0.2.1", Ports: []core.ServicePort{{Name: "http", Port: 8081, Protocol: core.ProtocolTCP}}},
	}
}

func TestInvalidService(t *testing.T) {
	for name, edit := range map[string]func(*core.Service){
		"external":     func(s *core.Service) { s.Spec.Type = core.ServiceTypeExternalName },
		"headless":     func(s *core.Service) { s.Spec.ClusterIP = core.ClusterIPNone },
		"pending":      func(s *core.Service) { s.Spec.ClusterIP = "" },
		"missing port": func(s *core.Service) { s.Spec.Ports[0].Name = "grpc" },
		"udp":          func(s *core.Service) { s.Spec.Ports[0].Protocol = core.ProtocolUDP },
		"multiple default ports": func(s *core.Service) {
			s.Annotations = nil
			s.Spec.Ports = append(s.Spec.Ports, core.ServicePort{Name: "other", Port: 9000, Protocol: core.ProtocolTCP})
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc := routeService()
			edit(svc)
			if !delegate(svc).Invalid {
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
	src := K8sServiceSource{Services: client.Services("ns")}
	table := state.NewRuntime(0)
	events := make(chan string, 12)
	go src.Run(ctx, func(_ context.Context, e event.Event) error {
		table.Apply(e)
		events <- e.Key
		return nil
	})
	check := func(key string, invalid, present bool, url string) {
		t.Helper()
		select {
		case got := <-events:
			route := table.View(key, time.Now()).Delegate
			if got != key || route.Invalid != invalid || present && route.URL != url {
				t.Fatalf("expected %s invalid=%t url=%s, got %s %+v", key, invalid, url, got, route)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	check("ws/ep", false, true, "http://pool.ns.svc:8081")
	replacement := routeService()
	replacement.UID = "replacement"
	stream.Modify(replacement)
	check("ws/ep", false, true, "http://pool.ns.svc:8081")
	other := routeService()
	other.Name, other.UID = "other", "second"
	stream.Add(other)
	check("ws/ep", true, false, "")
	moved := other.DeepCopy()
	moved.Labels["endpoint"] = "new"
	stream.Modify(moved)
	check("ws/ep", false, true, "http://pool.ns.svc:8081")
	check("ws/new", false, true, "http://other.ns.svc:8081")
	stream.Delete(moved)
	check("ws/new", false, false, "")
	moved.Labels["neutree.ai/delegate"] = "false"
	stream.Modify(moved)
	check("ws/new", false, false, "")
}
