package state

import (
	"bytes"
	"encoding/json"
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
	for _, p := range []PolicyItem{{ID: "", URL: valid.URL}, {ID: "p", URL: "https://example/check?x=1"}, {ID: "p", URL: "ftp://example/check"}, {ID: "p", URL: "https://:8443/check"}} {
		if err := p.Validate(); err == nil {
			t.Fatalf("accepted invalid policy: %+v", p)
		}
	}
	if err := (PolicyItem{ID: "p", URL: valid.URL, OnOversize: "truncate", AllowMutations: []string{"messages"}}).Validate(); err == nil {
		t.Fatal("accepted messages mutation with truncate oversize policy")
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

func TestPolicyParamsValidationAndClone(t *testing.T) {
	validObject := json.RawMessage(`{"rule":"strict"}`)
	maxObject := json.RawMessage(`{"x":"` + strings.Repeat("a", 16376) + `"}`)

	for _, tc := range []struct {
		name string
		raw  json.RawMessage
		ok   bool
	}{
		{name: "unset", raw: nil, ok: true},
		{name: "object", raw: validObject, ok: true},
		{name: "empty object", raw: json.RawMessage(`{}`), ok: true},
		{name: "maximum size", raw: maxObject, ok: true},
		{name: "null", raw: json.RawMessage(`null`)},
		{name: "array", raw: json.RawMessage(`[]`)},
		{name: "string", raw: json.RawMessage(`"x"`)},
		{name: "number", raw: json.RawMessage(`123`)},
		{name: "boolean", raw: json.RawMessage(`true`)},
		{name: "whitespace", raw: json.RawMessage(" \t\n")},
		{name: "invalid JSON", raw: json.RawMessage(`{"x"`)},
		{name: "too large", raw: json.RawMessage(`{"x":"` + strings.Repeat("a", 16377) + `"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := PolicyItem{ID: "params", URL: "https://policy.example/check", Params: tc.raw}
			err := item.Validate()
			if tc.ok && err != nil || !tc.ok && err == nil {
				t.Fatalf("Validate() error = %v, want valid = %v", err, tc.ok)
			}
		})
	}

	chain := PolicyChain{Request: []PolicyItem{{ID: "params", URL: "https://policy.example/check", Params: validObject}}}
	clone := chain.Clone()
	clone.Request[0].Params[len(clone.Request[0].Params)-2] = '2'
	if bytes.Equal(chain.Request[0].Params, clone.Request[0].Params) {
		t.Fatal("policy params share the clone's backing array")
	}
}
