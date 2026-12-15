package state

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/event"
)

func TestServiceRouteSnapshot(t *testing.T) {
	rt := NewRuntime(0)
	rt.EnableServiceRoutes()
	rt.Apply(EndpointTargetsEvent("ep", []PodTarget{{UID: "a", Passthrough: true, RoutingLogic: "other"}}))
	bind := func(b RouteBinding) RuntimeView {
		rt.Apply(event.Event{Kind: ServiceRoute, Key: "ep", Value: b})
		return rt.View("ep", time.Now())
	}
	direct := bind(RouteBinding{Mode: Direct, RoutingLogic: "rr"})
	if v := bind(RouteBinding{Mode: Delegate, DelegateURL: "http://pool"}); len(v.Pods) != 0 {
		t.Fatal("delegate exposed ordinary pods")
	}
	if direct.Binding.Mode != Direct || direct.Binding.RoutingLogic != "rr" || len(direct.Pods) != 1 {
		t.Fatalf("lost direct snapshot: %+v", direct)
	}
	if v := bind(RouteBinding{Mode: Passthrough, RoutingLogic: "rr"}); len(v.Pods) != 1 || v.Pods[0].Load != direct.Pods[0].Load {
		t.Fatal("binding change discarded live membership")
	}
}

func TestSnapshotPublication(t *testing.T) {
	var s Store
	if err := s.Apply(ConfigReplaceEvent(ConfigSnapshot{Routes: map[string]Route{"ep": {RoutingLogic: "kv_aware"}}})); err != nil {
		t.Fatal(err)
	}
	old := s.Config()
	if err := s.Apply(ConfigReplaceEvent(ConfigSnapshot{Kong: ":bad"})); err == nil || s.Config() != old {
		t.Fatal("bad config replaced live view")
	}
	if err := s.Apply(RouteDeleteEvent("ep")); err != nil || old.Routes["ep"].RoutingLogic != "kv_aware" || len(s.Config().Routes) != 0 {
		t.Fatal("snapshot isolation")
	}
}

func TestRuntimeMembershipAndResidency(t *testing.T) {
	now := time.Now()
	rt := NewRuntime(1)
	pods := func(ids ...string) {
		var ps []PodTarget
		for _, uid := range ids {
			ps = append(ps, PodTarget{UID: uid})
		}
		rt.Apply(EndpointTargetsEvent("ep", ps))
	}
	pods("a", "b")
	for _, id := range []string{"a", "b"} {
		rt.Apply((KVHint{Endpoint: "ep", Hash: 3, PodUID: id}).Event(now.Add(time.Second)))
	}
	v := rt.View("ep", now)
	load := v.Pods[0].Load
	if err := load.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	pods("a", "b")
	if rt.View("ep", now).Pods[0].Load != load {
		t.Fatal("lost inflight on renewal")
	}
	if score := v.LookupKVHints([]uint64{3}); score["a"] != 1 || score["b"] != 1 {
		t.Fatal(score)
	}
	pods("b")
	if score := rt.View("ep", now).LookupKVHints([]uint64{3}); len(score) != 1 || score["b"] != 1 {
		t.Fatal(score)
	}
	if score := rt.View("ep", now.Add(time.Second)).LookupKVHints([]uint64{3}); len(score) != 0 {
		t.Fatal(score)
	}
	load.Release()
	load.Arrive(now)
	load.Finish(now, now.Add(time.Second))
	if q, lat := load.Stats(now.Add(time.Second)); q != 1./60 || lat != 1 {
		t.Fatal(q, lat)
	}
	if q, lat := load.Stats(now.Add(62 * time.Second)); q != 0 || lat != -1 {
		t.Fatal(q, lat)
	}
}

func TestRuntimeMembershipExpiry(t *testing.T) {
	now := time.Now()
	rt := NewRuntime(1)
	for ep, expiry := range map[string]time.Time{"watch": {}, "temporary": now.Add(time.Minute)} {
		e := EndpointTargetsEvent(ep, []PodTarget{{UID: "pod"}})
		e.ExpiresAt = expiry
		rt.Apply(e)
	}
	later := now.Add(time.Hour)
	if len(rt.View("temporary", later).Pods) != 0 {
		t.Fatal("expired endpoint visible before sweep")
	}
	rt.Expire(later)
	if len(rt.View("watch", later).Pods) != 1 || len(rt.Endpoints()) != 1 {
		t.Fatal("incorrect members after sweep", rt.Endpoints())
	}
}

func TestRouteModelProtocols(t *testing.T) {
	var s Store
	if err := s.Apply(ConfigReplaceEvent(ConfigSnapshot{})); err != nil {
		t.Fatal(err)
	}
	route := Route{SupportedProtocols: []string{"openai.chat", "openai.responses"}, ModelProtocols: map[string][]string{"claude": {"anthropic.messages"}}}
	if err := s.Apply(RouteUpsertEvent("ep", route)); err != nil {
		t.Fatal(err)
	}
	live := s.Config()
	if r := live.Routes["ep"]; !slices.Equal(r.ProtocolsFor("claude"), []string{"anthropic.messages"}) || !slices.Equal(r.ProtocolsFor("other"), route.SupportedProtocols) {
		t.Fatal(r)
	}
	for _, bad := range []Route{
		{SupportedProtocols: []string{"openai.chat", "openai.chat"}},
		{ModelProtocols: map[string][]string{"m": {}}},
		{SupportedProtocols: []string{"openai.chat "}},
		{ModelProtocols: map[string][]string{"": {"openai.chat"}}},
		{ModelProtocols: map[string][]string{" claude": {"openai.chat"}}},
		{ModelProtocols: map[string][]string{"claude": {""}}},
		{ModelProtocols: map[string][]string{"claude": {"anthropic.\nmessages"}}},
	} {
		if err := s.Apply(RouteUpsertEvent("ep", bad)); err == nil || s.Config() != live {
			t.Fatalf("published invalid route: %+v", bad)
		}
	}
	if err := s.Apply(RouteDeleteEvent("ep")); err != nil || len(s.Config().Routes) != 0 {
		t.Fatal(err, s.Config())
	}
}
