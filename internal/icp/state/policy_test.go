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
	raw, err := json.Marshal(PolicyChain{Invalid: true})
	if err != nil || string(raw) != `{}` {
		t.Fatalf("invalid marker leaked into JSON: %s, %v", raw, err)
	}
}

func TestPolicyValidationRejectsRuntimeForbiddenHeadersAndAuditKeys(t *testing.T) {
	valid := PolicyItem{ID: "p", URL: "https://policy.example/check"}
	for _, header := range []string{"Authorization", "Content-Type", "X-Neutree-Internal-Test", "Connection", "X-Forwarded-For"} {
		p := valid
		p.ForwardHeaders = []string{header}
		if err := p.Validate(); err == nil {
			t.Fatalf("accepted forbidden policy header %q", header)
		}
	}
	for _, key := range []string{"bad key", strings.Repeat("a", 33)} {
		p := valid
		p.AllowedAuditTagKeys = []string{key}
		if err := p.Validate(); err == nil {
			t.Fatalf("accepted invalid audit tag key %q", key)
		}
	}
	if err := (func() error {
		p := valid
		p.ForwardHeaders = []string{"X-Team"}
		p.WriteHeaders = []string{"X-Result"}
		p.AllowedAuditTagKeys = []string{"rule_id"}
		return p.Validate()
	})(); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyValidationStreamAndStageParameterContracts(t *testing.T) {
	base := PolicyItem{ID: "p", URL: "https://policy.example/check", Input: InputConversation}
	if err := ValidatePolicyScope("global", PolicyChain{Request: []PolicyItem{{
		ID: "p", URL: base.URL, Input: InputConversation, MaxRequestBytes: 1024,
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePolicyScope("global", PolicyChain{ResponseStream: []PolicyItem{{
		ID: "p", URL: base.URL, Input: InputConversation, OnOversize: "reject",
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePolicyScope("global", PolicyChain{ResponseStream: []PolicyItem{{ID: "p", URL: base.URL, WindowBytes: 16 << 10, HoldbackBytes: 4096}}}); err != nil {
		t.Fatal("rejected stream window and holdback under default buffer:", err)
	}
	for _, tc := range []struct {
		name string
		item PolicyItem
	}{
		{"max inflight", PolicyItem{ID: "p", URL: base.URL, MaxInflight: MaxPolicyInflight}},
		{"max request bytes", PolicyItem{ID: "p", URL: base.URL, MaxRequestBytes: MaxMaxRequestBytes}},
		{"max buffer bytes", PolicyItem{ID: "p", URL: base.URL, MaxBufferBytes: MaxMaxBufferBytes}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.item.Validate(); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, tc := range []struct {
		name string
		item PolicyItem
	}{
		{"max inflight", PolicyItem{ID: "p", URL: base.URL, MaxInflight: MaxPolicyInflight + 1}},
		{"max request bytes", PolicyItem{ID: "p", URL: base.URL, MaxRequestBytes: MaxMaxRequestBytes + 1}},
		{"max buffer bytes", PolicyItem{ID: "p", URL: base.URL, MaxBufferBytes: MaxMaxBufferBytes + 1}},
	} {
		t.Run(tc.name+" over limit", func(t *testing.T) {
			if err := tc.item.Validate(); err == nil {
				t.Fatal("accepted value over limit")
			}
		})
	}
	for _, tc := range []struct {
		name  string
		stage string
		item  PolicyItem
	}{
		{"window exceeds buffer", StageResponseStream, PolicyItem{ID: "p", URL: base.URL, WindowBytes: 1024, HoldbackBytes: 16, MaxBufferBytes: 1024}},
		{"truncate on response", StageResponse, PolicyItem{ID: "p", URL: base.URL, Input: InputConversation, OnOversize: "truncate"}},
		{"request bytes on metadata", StageRequest, PolicyItem{ID: "p", URL: base.URL, Input: "metadata", MaxRequestBytes: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := PolicyChain{}
			switch tc.stage {
			case StageRequest:
				chain.Request = []PolicyItem{tc.item}
			case StageResponse:
				chain.Response = []PolicyItem{tc.item}
			case StageResponseStream:
				chain.ResponseStream = []PolicyItem{tc.item}
			}
			if err := ValidatePolicyScope("global", chain); err == nil {
				t.Fatal("accepted invalid policy contract")
			}
		})
	}
}

func TestConfigSnapshotNormalizesPolicyDefaults(t *testing.T) {
	for _, replace := range []bool{false, true} {
		var store Store
		if replace {
			if err := store.Apply(ConfigReplaceEvent(ConfigSnapshot{Policies: map[string]PolicyChain{
				"global": {Request: []PolicyItem{{ID: "p", URL: "https://policy.example/check"}}},
			}})); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := store.Apply(ConfigReplaceEvent(ConfigSnapshot{})); err != nil {
				t.Fatal(err)
			}
			if err := store.Apply(PolicyUpsertEvent("global", PolicyChain{Request: []PolicyItem{{ID: "p", URL: "https://policy.example/check"}}})); err != nil {
				t.Fatal(err)
			}
		}

		item := store.Config().Policies["global"].Request[0]
		if item.FailMode != "close" || item.OnOversize != "reject" {
			t.Fatalf("defaults were not persisted: %+v", item)
		}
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
