package calloutbuiltin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
)

func TestHandlerEndpoints(t *testing.T) {
	handler := Handler()
	cases := []struct {
		name string
		path string
		body any
		want map[string]any
	}{
		{
			name: "header modifier",
			path: pathHeaderModifier,
			body: callout.Request{APIVersion: "v1", Stage: "request", Params: json.RawMessage(`{"headers":[{"name":"X-Tenant","value":"dept-a"}]}`)},
			want: map[string]any{"set_headers": map[string]any{"X-Tenant": "dept-a"}},
		},
		{
			name: "system prompt",
			path: pathSystemPrompt,
			body: callout.Request{APIVersion: "v1", Stage: "request", Params: json.RawMessage(`{"prefix":"follow policy"}`)},
			want: map[string]any{"system_prompt_prefix": "follow policy"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := postJSON(t, handler, tc.path, tc.body)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", response.Code, response.Body.String())
			}
			var got callout.Response
			if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Decision != "allow" {
				t.Fatalf("decision = %q", got.Decision)
			}
			for key, want := range tc.want {
				var value any
				if err := json.Unmarshal(got.Mutations[key], &value); err != nil {
					t.Fatal(err)
				}
				wantJSON, _ := json.Marshal(want)
				gotJSON, _ := json.Marshal(value)
				if string(gotJSON) != string(wantJSON) {
					t.Fatalf("mutation %s = %s, want %s", key, gotJSON, wantJSON)
				}
			}
		})
	}
}

func TestMalformedBuiltinRequests(t *testing.T) {
	handler := Handler()
	const guard = `{"keywords":["BLOCK"],"keyword_action":"deny"}`
	const message = `"stage":"request","messages":[]`
	for _, tc := range []struct{ name, path, payload, params string }{
		{"missing request payload", pathContentGuardrail, `"stage":"request"`, guard},
		{"missing response payload", pathContentGuardrail, `"stage":"response"`, guard},
		{"missing stream payload", pathContentGuardrail, `"stage":"response_stream"`, guard},
		{"missing window", pathContentGuardrail, `"stage":"response_stream","window":null`, guard},
		{"empty keyword", pathContentGuardrail, message, `{"keywords":[""],"keyword_action":"deny"}`},
		{"oversized keyword", pathContentGuardrail, message, `{"keywords":["` + strings.Repeat("字", 22) + `"],"keyword_action":"deny"}`},
		{"invalid UTF-8", pathContentGuardrail, message, `{"keywords":["` + "\xff" + `"],"keyword_action":"deny"}`},
		{"missing keyword action", pathContentGuardrail, message, `{"keywords":["BLOCK"]}`},
		{"deny message on audit", pathContentGuardrail, message, `{"keywords":["BLOCK"],"keyword_action":"audit","deny_message":"blocked"}`},
		{"unknown PII", pathContentGuardrail, message, `{"pii_types":["unknown"],"pii_action":"mask"}`},
		{"missing PII action", pathContentGuardrail, message, `{"pii_types":["cn_phone"]}`},
		{"duplicate header", pathHeaderModifier, `"stage":"request"`, `{"headers":[{"name":"X-Foo","value":"a"},{"name":"x-foo","value":"b"}]}`},
		{"forbidden header", pathHeaderModifier, `"stage":"request"`, `{"headers":[{"name":"api-key","value":"v"}]}`},
		{"invalid header value", pathHeaderModifier, `"stage":"request"`, `{"headers":[{"name":"X-Foo","value":"a\r\nb"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"api_version":"v1",` + tc.payload + `,"params":` + tc.params + `}`
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(body)))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestContentGuardrailBoundariesAndDeny(t *testing.T) {
	handler := Handler()
	params := `{"keywords":["BLOCK"],"keyword_action":"deny","deny_message":"blocked","pii_types":["cn_phone","cn_id_card"],"pii_action":"mask"}`
	blocked := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "request", Params: json.RawMessage(params),
		RequestPayload: &callout.RequestPayload{Messages: []callout.Message{{Parts: []callout.MessagePart{{ID: 0, Text: "BLOCK 13800138000"}}}}},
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
		RequestPayload: &callout.RequestPayload{Messages: []callout.Message{{Parts: []callout.MessagePart{{ID: 0, Text: "13800138000 11010519491231002X 113800138000"}}}}},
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
	if len(edits) != 1 || edits[0].Text != "138****8000 110***********002X 113800138000" {
		t.Fatalf("unexpected edits: %+v", edits)
	}

	refusal := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "response", Params: json.RawMessage(`{"pii_types":["cn_phone"],"pii_action":"mask"}`),
		ResponsePayload: &callout.ResponsePayload{Blocks: []callout.Block{{ID: 1, Type: "refusal", Text: "13800138000"}}},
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
	if len(refusalEdits) != 1 || refusalEdits[0].ID != 1 || refusalEdits[0].Text != "138****8000" {
		t.Fatalf("unexpected refusal edits: %+v", refusalEdits)
	}
}

func TestContentGuardrailStreamCrossWindow(t *testing.T) {
	handler := Handler()
	params := json.RawMessage(`{"pii_types":["cn_phone"],"pii_action":"mask"}`)
	first := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "response_stream", Params: params,
		StreamPayload: &callout.StreamPayload{Window: &callout.StreamWindow{Text: "prefix138", Lookahead: "00138000"}},
	})
	second := postJSON(t, handler, pathContentGuardrail, callout.Request{
		APIVersion: "v1", Stage: "response_stream", Params: params,
		StreamPayload: &callout.StreamPayload{Window: &callout.StreamWindow{ContextTail: "prefix138", Text: "00138000", IsFinal: true}},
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
	if firstText != "prefix138****8000" || secondText != "" {
		t.Fatalf("unexpected stream edits: %q and %q", firstText, secondText)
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
			params:     `{"keywords":["tel:138"],"keyword_action":"audit"}`,
			text:       "tel:13800138000",
			wantText:   "tel:13800138000",
			wantPIITag: false,
		},
		{
			name:       "overlapping keyword keeps pii mask",
			params:     `{"keywords":["tel:138"],"keyword_action":"audit","pii_types":["cn_phone"],"pii_action":"mask"}`,
			text:       "tel:13800138000",
			wantText:   "tel:138****8000",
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
			params:  `{"pii_types":["cn_phone"],"pii_action":"mask"}`,
			context: "prefix13800138000",
			text:    "clean",
			wantPII: false,
		},
		{
			name:      "pii in lookahead",
			params:    `{"pii_types":["cn_phone"],"pii_action":"mask"}`,
			text:      "clean",
			lookahead: "13800138000",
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

func postJSON(t *testing.T, handler http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(encoded)))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}
