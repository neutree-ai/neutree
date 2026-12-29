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
		{"oversized keyword", pathContentGuardrail, message, `{"keywords":["` + strings.Repeat("é", 33) + `"],"keyword_action":"deny"}`},
		{"invalid UTF-8", pathContentGuardrail, message, `{"keywords":["` + "\xff" + `"],"keyword_action":"deny"}`},
		{"missing keyword action", pathContentGuardrail, message, `{"keywords":["BLOCK"]}`},
		{"deny message on audit", pathContentGuardrail, message, `{"keywords":["BLOCK"],"keyword_action":"audit","deny_message":"blocked"}`},
		{"unknown PII", pathContentGuardrail, message, `{"pii_types":["unknown"],"pii_action":"mask"}`},
		{"duplicate PII", pathContentGuardrail, message, `{"pii_types":["email","email"],"pii_action":"mask"}`},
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
