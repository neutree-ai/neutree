package state

import (
	"slices"
	"testing"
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
