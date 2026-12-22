package state

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestSnapshotPublication(t *testing.T) {
	var s Store
	if err := s.Apply(ConfigReplaceEvent(ConfigSnapshot{Routes: map[string]Route{"ep": {SupportedProtocols: []string{"openai.chat"}}}})); err != nil {
		t.Fatal(err)
	}
	old := s.Config()
	if err := s.Apply(ConfigReplaceEvent(ConfigSnapshot{Kong: ":bad"})); err == nil || s.Config() != old {
		t.Fatal("bad config replaced live view")
	}
	if err := s.Apply(RouteDeleteEvent("ep")); err != nil || !slices.Equal(old.Routes["ep"].SupportedProtocols, []string{"openai.chat"}) || len(s.Config().Routes) != 0 {
		t.Fatal("snapshot isolation")
	}
}

func TestBackendMembershipAndLoad(t *testing.T) {
	now := time.Now()
	backends := NewBackend(1)
	pods := func(ids ...string) {
		var ps []PodTarget
		for _, uid := range ids {
			ps = append(ps, PodTarget{UID: uid})
		}
		backends.Apply(EndpointTargetsEvent("ep", ps))
	}
	pods("a", "b")
	v := backends.View("ep")
	load := v.Pods[0].Load
	if err := load.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	pods("a", "b")
	if backends.View("ep").Pods[0].Load != load {
		t.Fatal("lost inflight on renewal")
	}
	pods("b")
	if len(backends.View("ep").Pods) != 1 || backends.View("ep").Pods[0].UID != "b" {
		t.Fatal(backends.View("ep").Pods)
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

func TestKVResidency(t *testing.T) {
	now := time.Now()
	backends := NewBackend(0)
	backends.Apply(EndpointTargetsEvent("ep", []PodTarget{{UID: "a"}, {UID: "b"}}))
	kv := NewKVTable()
	for _, id := range []string{"a", "b"} {
		kv.Apply((KVHint{Endpoint: "ep", Hash: 3, PodUID: id}).Event(now.Add(time.Second)))
	}
	if score := kv.Lookup(backends.View("ep"), []uint64{3}, now); score["a"] != 1 || score["b"] != 1 {
		t.Fatal(score)
	}
	kv.Expire(now.Add(time.Second))
	if score := kv.Lookup(backends.View("ep"), []uint64{3}, now.Add(time.Second)); len(score) != 0 {
		t.Fatal(score)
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
