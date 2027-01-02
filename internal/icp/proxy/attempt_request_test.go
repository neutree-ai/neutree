package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestUpstreamJSONBody(t *testing.T) {
	raw := []byte(strings.Repeat("abc", 32768))
	body := upstreamJSONBody(raw)
	got := make([]byte, len(raw))
	for offset := 0; offset < len(got); {
		n, err := body.Read(got[offset:min(offset+4093, len(got))])
		if err != nil || n == 0 {
			t.Fatalf("read at %d: n=%d err=%v", offset, n, err)
		}
		offset += n
	}
	if body != nil || string(got) != string(raw) {
		t.Fatal("body retained or changed after final read")
	}
	if n, err := body.Read(got); n != 0 || err != io.EOF {
		t.Fatalf("expected EOF, got %d, %v", n, err)
	}
}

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

func TestConversionLogsDroppedFeatureNames(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)

	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer kong.Close()

	rec := httptest.NewRecorder()
	appFor(t, kong.URL).ServeHTTP(rec, post("/workspace/ws/endpoint/ep/anthropic/v1/messages",
		`{"model":"m","max_tokens":8,"container":"private-id","messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"document","title":"private-title"}]}]}`))
	if rec.Code != http.StatusOK || !strings.Contains(logs.String(), "container content.document") || strings.Contains(logs.String(), "private") {
		t.Fatal(rec.Code, rec.Body.String(), logs.String())
	}
}

type noDroppedCodec struct{ protocol.Codec }

func (c noDroppedCodec) DecodeRequest(e protocol.Envelope) (protocol.Request, error) {
	r, err := c.Codec.DecodeRequest(e)
	r.Dropped = nil

	return r, err
}

func TestConversionAcceptsCodecWithoutDropped(t *testing.T) {
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer kong.Close()
	app := appFor(t, kong.URL)
	app.Codecs[protocol.AnthropicMessages] = noDroppedCodec{app.Codecs[protocol.AnthropicMessages]}

	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post("/workspace/ws/endpoint/ep/anthropic/v1/messages", `{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
}

func TestChatPassthroughKeepsUpstreamFields(t *testing.T) {
	var got string
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = string(raw)
		io.WriteString(w, `{"choices":[]}`)
	}))
	defer kong.Close()
	app := appFor(t, kong.URL)

	for _, tc := range []struct{ name, body string }{
		{"state fields", `{"model":"m","store":true,"background":true,"previous_response_id":"r","conversation":"c","messages":[]}`},
		{"null references", `{"model":"m","previous_response_id":null,"conversation":null,"messages":[]}`},
		{"file id", `{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"f"}}]}]}`},
		{"image source", `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"asset://a"}},{"type":"image_url","image_url":"https://x.example/a.png"}]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, post(chatPath, tc.body))
			if rec.Code != http.StatusOK || got != tc.body {
				t.Fatalf("status=%d upstream=%s", rec.Code, got)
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
