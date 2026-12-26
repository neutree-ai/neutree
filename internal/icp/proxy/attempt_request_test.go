package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestNativeRouteProtocol(t *testing.T) {
	for _, tc := range []struct {
		path, wire string
		status     int
	}{
		{"/v1/embeddings", "anthropic.messages", 200},
		{"/v1/chat/completions", "vendor.unknown", 501},
		{"/v1/embeddings", "vendor.unknown", 501},
	} {
		t.Run(tc.path+"/"+tc.wire, func(t *testing.T) {
			const key = "/workspace/ws/endpoint/ep"
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != key+tc.path {
					t.Error(r.URL)
				}
				var fields map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&fields); err != nil || fields["temperature"] != nil {
					t.Errorf("unexpected native request: %v, %v", fields, err)
				}
				fmt.Fprint(w, "{}")
			}))
			defer upstream.Close()
			s := appFor(t, upstream.URL)
			if err := s.Store.Apply(state.RouteUpsertEvent(key, state.Route{
				SupportedProtocols: []string{tc.wire},
				ModelDefaults:      map[string]map[string]json.RawMessage{"m": {"temperature": json.RawMessage("0.7")}},
			})); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, post(key+tc.path, `{"model":"m"}`))
			if rec.Code != tc.status || tc.status == 501 && !strings.Contains(rec.Body.String(), "protocol_conversion_unavailable") {
				t.Fatal(rec.Code, rec.Body.String())
			}
		})
	}
}

func TestSelectConversationalWire(t *testing.T) {
	route := state.Route{
		SupportedProtocols: []string{"openai.responses", "openai.chat"},
		ModelProtocols:     map[string][]string{"claude": {"anthropic.messages"}},
	}
	for _, tc := range []struct {
		model        string
		client, want protocol.ID
	}{
		{"m", protocol.OpenAIChat, protocol.OpenAIChat},
		{"m", protocol.AnthropicMessages, protocol.OpenAIResponses},
		{"claude", protocol.OpenAIChat, protocol.AnthropicMessages},
	} {
		x := exchange{RequestContext: RequestContext{IngressContext: IngressContext{Wire: tc.client}, Model: tc.model}}
		if got := x.targetWire(route); got != tc.want {
			t.Errorf("model %s, client %s: got %s, want %s", tc.model, tc.client, got, tc.want)
		}
	}
}
