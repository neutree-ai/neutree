package calloutbuiltin

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
)

func TestContentGuardrailBoundariesAndDeny(t *testing.T) {
	handler := Handler()
	params := `{"keywords":["BLOCK"],"keyword_action":"deny","deny_message":"blocked","pii_types":["email"],"pii_action":"mask"}`
	blocked := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "request", Params: json.RawMessage(params),
		RequestPayload: &callout.RequestPayload{Messages: []callout.Message{{Parts: []callout.MessagePart{{ID: 0, Text: "BLOCK alice@example.com"}}}}},
	})
	var denied callout.Response
	if err := json.Unmarshal(blocked.Body.Bytes(), &denied); err != nil {
		t.Fatal(err)
	}
	if denied.Decision != "deny" || denied.Deny == nil || denied.Deny.Code != "content_keyword_blocked" || denied.Mutations["messages"] != nil {
		t.Fatalf("unexpected deny response: %s", blocked.Body.String())
	}

	masked := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "request", Params: json.RawMessage(`{"pii_types":["cn_phone","cn_id_card"],"pii_action":"mask"}`),
		RequestPayload: &callout.RequestPayload{Messages: []callout.Message{{Parts: []callout.MessagePart{{ID: 0, Text: "19000000001 10000000000000000X 119000000001"}}}}},
	})
	var allowed callout.Response
	if err := json.Unmarshal(masked.Body.Bytes(), &allowed); err != nil {
		t.Fatal(err)
	}
	var edits []struct {
		ID   int    `json:"id"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(allowed.Mutations["messages"], &edits); err != nil {
		t.Fatal(err)
	}
	if len(edits) != 1 || edits[0].Text != "190****0001 100***********000X 119000000001" {
		t.Fatalf("unexpected edits: %+v", edits)
	}

	refusal := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "response", Params: json.RawMessage(`{"pii_types":["email"],"pii_action":"mask"}`),
		ResponsePayload: &callout.ResponsePayload{Blocks: []callout.Block{{ID: 1, Type: "refusal", Text: "alice@example.com"}}},
	})
	var refusalResponse callout.Response
	if err := json.Unmarshal(refusal.Body.Bytes(), &refusalResponse); err != nil {
		t.Fatal(err)
	}
	var refusalEdits []struct {
		ID   int    `json:"id"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(refusalResponse.Mutations["text"], &refusalEdits); err != nil {
		t.Fatal(err)
	}
	if len(refusalEdits) != 1 || refusalEdits[0].ID != 1 || refusalEdits[0].Text != "a***@example.com" {
		t.Fatalf("unexpected refusal edits: %+v", refusalEdits)
	}
}

func TestContentGuardrailStreamCrossWindow(t *testing.T) {
	handler := Handler()
	params := json.RawMessage(`{"pii_types":["email"],"pii_action":"mask"}`)
	first := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "response_stream", Params: params,
		StreamPayload: &callout.StreamPayload{Window: &callout.StreamWindow{Text: "email alice@", Lookahead: "example.com"}},
	})
	second := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "response_stream", Params: params,
		StreamPayload: &callout.StreamPayload{Window: &callout.StreamWindow{ContextTail: "email alice@", Text: "example.com", IsFinal: true}},
	})
	var firstResponse, secondResponse callout.Response
	if err := json.Unmarshal(first.Body.Bytes(), &firstResponse); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &secondResponse); err != nil {
		t.Fatal(err)
	}
	var firstText, secondText string
	if err := json.Unmarshal(firstResponse.Mutations["text"], &firstText); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(secondResponse.Mutations["text"], &secondText); err != nil {
		t.Fatal(err)
	}
	if firstText != "email a***@example.com" || secondText != "" {
		t.Fatalf("unexpected stream edits: %q and %q", firstText, secondText)
	}
}

func TestContentGuardrailStreamDropsOverlappingCardAuditMatch(t *testing.T) {
	handler := Handler()
	response := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "response_stream",
		Params: json.RawMessage(`{"pii_types":["credit_card"],"pii_action":"mask"}`),
		StreamPayload: &callout.StreamPayload{Window: &callout.StreamWindow{
			ContextTail: "4111 ", Text: "1111 1111 1111 2024", IsFinal: true,
		}},
	})
	var got callout.Response
	if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var text string
	if err := json.Unmarshal(got.Mutations["text"], &text); err != nil {
		t.Fatal(err)
	}
	if text != " 2024" {
		t.Fatalf("text mutation = %q, want %q", text, " 2024")
	}
	var tags map[string]string
	if err := json.Unmarshal(got.Mutations["audit_tags"], &tags); err != nil {
		t.Fatal(err)
	}
	if _, found := tags["pii_match"]; found {
		t.Fatalf("unexpected pii_match tag: %+v", tags)
	}
}

func BenchmarkCreditCardNumericRows(b *testing.B) {
	for _, sep := range []struct{ name, value string }{{"space", " "}, {"hyphen", "-"}} {
		for _, n := range []int{256, 1024, 2048} {
			b.Run(fmt.Sprintf("%s/%d", sep.name, n), func(b *testing.B) {
				// Four-digit groups exercise the scan limit even after the first-group check.
				row := strings.Repeat("0000"+sep.value, n-1) + "0000"
				b.SetBytes(int64(len(row)))
				b.ReportAllocs()
				for b.Loop() {
					if len(findCreditCardMatches(row)) != 0 {
						b.Fatal("unexpected card match")
					}
				}
			})
		}
	}
}

func TestContentGuardrailGlobalPII(t *testing.T) {
	handler := Handler()
	local := strings.Repeat("a", 64)
	domain := strings.Repeat("b", 58) + ".ab"
	maxEmail := local + "@" + domain
	maxEmailMasked := local[:1] + "***@" + domain
	longEmail := local + "@" + strings.Repeat("b", 60) + ".ab"

	for _, tc := range []struct {
		name   string
		params string
		text   string
		want   string
	}{
		{name: "email", params: `{"pii_types":["email"],"pii_action":"mask"}`, text: "Email alice@example.com.", want: "Email a***@example.com."},
		{name: "single character email local", params: `{"pii_types":["email"],"pii_action":"mask"}`, text: "a@example.com", want: "***@example.com"},
		{name: "maximum email", params: `{"pii_types":["email"],"pii_action":"mask"}`, text: maxEmail, want: maxEmailMasked},
		{name: "overlong email", params: `{"pii_types":["email"],"pii_action":"mask"}`, text: longEmail, want: longEmail},
		{name: "hyphen card", params: `{"pii_types":["credit_card"],"pii_action":"mask"}`, text: "4111-1111-1111-1111", want: "****-****-****-1111"},
		{name: "space card with CVV", params: `{"pii_types":["credit_card"],"pii_action":"mask"}`, text: "4111 1111 1111 1111 999", want: "**** **** **** 1111 999"},
		{name: "nineteen digit card with CVV", params: `{"pii_types":["credit_card"],"pii_action":"mask"}`, text: "4000 0000 0000 0000 006 123", want: "**** **** **** ***0 006 123"},
		{name: "card after prose number", params: `{"pii_types":["credit_card"],"pii_action":"mask"}`, text: "Card 1 4111 1111 1111 1111", want: "Card 1 **** **** **** 1111"},
		{name: "long hyphenated number", params: `{"pii_types":["credit_card"],"pii_action":"mask"}`, text: "4111-1111-1111-1111-1111-1111", want: "4111-1111-1111-1111-1111-1111"},
		{name: "uuid", params: `{"pii_types":["credit_card"],"pii_action":"mask"}`, text: "550e8400-e29b-41d4-a716-446655440000", want: "550e8400-e29b-41d4-a716-446655440000"},
		{name: "id wins same span", params: `{"pii_types":["credit_card","cn_id_card"],"pii_action":"mask"}`, text: "100000000000000008", want: "100***********0008"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := postJSON(t, handler, pathContentGuardrail, callout.Request{
				APIVersion: "v1", Stage: "request", Params: json.RawMessage(tc.params),
				RequestPayload: &callout.RequestPayload{Messages: []callout.Message{{Parts: []callout.MessagePart{{ID: 0, Text: tc.text}}}}},
			})
			var got callout.Response
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			var edits []struct {
				Text string `json:"text"`
			}
			if got.Mutations["messages"] != nil {
				if err := json.Unmarshal(got.Mutations["messages"], &edits); err != nil {
					t.Fatal(err)
				}
			}
			if len(edits) == 0 {
				if tc.want != tc.text {
					t.Fatalf("missing edit for %q", tc.name)
				}
				return
			}
			if len(edits) != 1 || edits[0].Text != tc.want {
				t.Fatalf("unexpected edits: %+v", edits)
			}
		})
	}
}

func TestContentGuardrailKeywordAuditDoesNotAffectPII(t *testing.T) {
	handler := Handler()
	for _, tc := range []struct {
		name       string
		params     string
		text       string
		wantText   string
		wantPIITag bool
	}{
		{
			name:       "keyword audit only",
			params:     `{"keywords":["mailto:alice"],"keyword_action":"audit"}`,
			text:       "mailto:alice@example.com",
			wantText:   "mailto:alice@example.com",
			wantPIITag: false,
		},
		{
			name:       "overlapping keyword keeps pii mask",
			params:     `{"keywords":["mailto:alice"],"keyword_action":"audit","pii_types":["email"],"pii_action":"mask"}`,
			text:       "mailto:alice@example.com",
			wantText:   "mailto:a***@example.com",
			wantPIITag: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := postJSON(t, handler, pathContentGuardrail, callout.Request{
				APIVersion: "v1", Stage: "request", Params: json.RawMessage(tc.params),
				RequestPayload: &callout.RequestPayload{Messages: []callout.Message{{Parts: []callout.MessagePart{{ID: 0, Text: tc.text}}}}},
			})
			var got callout.Response
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			var tags map[string]string
			if err := json.Unmarshal(got.Mutations["audit_tags"], &tags); err != nil {
				t.Fatal(err)
			}
			if _, found := tags["pii_match"]; found != tc.wantPIITag {
				t.Fatalf("pii_match present = %t, tags = %+v", found, tags)
			}
			if _, found := tags["pii_action"]; found != tc.wantPIITag {
				t.Fatalf("pii_action present = %t, tags = %+v", found, tags)
			}
			if tc.wantText == tc.text {
				if got.Mutations["messages"] != nil {
					t.Fatalf("unexpected message mutation: %s", got.Mutations["messages"])
				}
				return
			}
			var edits []struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(got.Mutations["messages"], &edits); err != nil {
				t.Fatal(err)
			}
			if len(edits) != 1 || edits[0].Text != tc.wantText {
				t.Fatalf("unexpected edits: %+v", edits)
			}
		})
	}
}

func TestContentGuardrailStreamOnlyAuditsCurrentWindow(t *testing.T) {
	handler := Handler()
	for _, tc := range []struct {
		name        string
		params      string
		context     string
		text        string
		lookahead   string
		wantKeyword bool
		wantPII     bool
		wantDeny    bool
	}{
		{
			name:        "keyword in context tail",
			params:      `{"keywords":["BLOCK"],"keyword_action":"deny"}`,
			context:     "BLOCK",
			text:        "clean",
			wantKeyword: false,
		},
		{
			name:        "keyword in lookahead",
			params:      `{"keywords":["BLOCK"],"keyword_action":"deny"}`,
			text:        "clean",
			lookahead:   "BLOCK",
			wantKeyword: false,
			wantDeny:    false,
		},
		{
			name:    "pii in context tail",
			params:  `{"pii_types":["email"],"pii_action":"mask"}`,
			context: "alice@example.com ",
			text:    "clean",
			wantPII: false,
		},
		{
			name:      "pii in lookahead",
			params:    `{"pii_types":["email"],"pii_action":"mask"}`,
			text:      "clean ",
			lookahead: "alice@example.com",
			wantPII:   false,
		},
		{
			name:        "self-overlapping keyword reaches active text",
			params:      `{"keywords":["ABAB"],"keyword_action":"audit"}`,
			context:     "AB",
			text:        "AB",
			lookahead:   "AB",
			wantKeyword: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := postJSON(t, handler, pathContentGuardrail, callout.Request{
				APIVersion: "v1", Stage: "response_stream", Params: json.RawMessage(tc.params),
				StreamPayload: &callout.StreamPayload{Window: &callout.StreamWindow{
					ContextTail: tc.context, Text: tc.text, Lookahead: tc.lookahead,
				}},
			})
			var got callout.Response
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if (got.Decision == "deny") != tc.wantDeny {
				t.Fatalf("decision = %q, want deny = %t", got.Decision, tc.wantDeny)
			}
			var tags map[string]string
			if err := json.Unmarshal(got.Mutations["audit_tags"], &tags); err != nil {
				t.Fatal(err)
			}
			if _, found := tags["keyword_match"]; found != tc.wantKeyword {
				t.Fatalf("keyword_match present = %t, tags = %+v", found, tags)
			}
			if _, found := tags["pii_match"]; found != tc.wantPII {
				t.Fatalf("pii_match present = %t, tags = %+v", found, tags)
			}
			if got.Mutations["text"] != nil {
				t.Fatalf("unexpected stream mutation: %s", got.Mutations["text"])
			}
		})
	}
}
