package state

import (
	"strings"
	"testing"
)

func TestPolicySnapshotCloneAndFold(t *testing.T) {
	var store Store
	if err := store.Apply(ConfigReplaceEvent(ConfigSnapshot{})); err != nil {
		t.Fatal(err)
	}
	item := PolicyItem{ID: "audit", URL: "https://policy.example/check"}
	if err := store.Apply(PolicyUpsertEvent("global", PolicyChain{Request: []PolicyItem{item}})); err != nil {
		t.Fatal(err)
	}
	old := store.Config()
	if err := store.Apply(RouteUpsertEvent("ep", Route{})); err != nil {
		t.Fatal(err)
	}
	if store.Config().Policies["global"].Request[0].ID != "audit" {
		t.Fatal("route update dropped policy")
	}
	if old == store.Config() {
		t.Fatal("published policy was mutable")
	}
	if err := store.Apply(PolicyDeleteEvent("global")); err != nil || len(store.Config().Policies) != 0 {
		t.Fatal(err)
	}
}

func TestPolicyValidation(t *testing.T) {
	valid := PolicyItem{ID: "p", URL: "https://policy.example/check"}
	if err := ValidatePolicyScope("route:/workspace/ws/endpoint/e", PolicyChain{Response: []PolicyItem{valid}}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []PolicyItem{{ID: "", URL: valid.URL}, {ID: "p", URL: "https://example/check?x=1"}, {ID: "p", URL: "ftp://example/check"}} {
		if err := p.Validate(); err == nil {
			t.Fatalf("accepted invalid policy: %+v", p)
		}
	}

	for _, p := range []PolicyItem{
		{ID: "p", URL: valid.URL, Credential: "   "},
		{ID: "p", URL: valid.URL, Credential: "line\nfeed"},
		{ID: "p", URL: valid.URL, Credential: strings.Repeat("a", 8193)},
		{ID: "p", URL: valid.URL, CredentialHeader: "bad name"},
	} {
		if err := p.Validate(); err == nil {
			t.Fatal("accepted invalid credential or header")
		}
	}
	if err := (PolicyItem{ID: "p", URL: valid.URL, Credential: strings.Repeat("a", 8192)}).Validate(); err != nil {
		t.Fatal(err)
	}
}
