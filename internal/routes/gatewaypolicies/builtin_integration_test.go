package gatewaypolicies

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/calloutbuiltin"
	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestCompiledBuiltinsThroughGateway(t *testing.T) {
	server := httptest.NewServer(calloutbuiltin.Handler())
	defer server.Close()

	const guard = `{"id":"guard","builtin":"content_guardrail","config":{"pii_types":["email","credit_card"],"pii_action":"mask"}}`
	var chain apiChain[intentItem]
	require.NoError(t, json.Unmarshal([]byte(`{
		"request": [
			{"id":"headers","builtin":"header_modifier","config":{"headers":[{"name":"X-Tenant","value":"dept-a"}]}},
			{"id":"prompt","builtin":"system_prompt","config":{"prefix":"follow policy"}},
			`+guard+`
		],
		"response": [`+guard+`],
		"response_stream": [`+guard+`]
	}`), &chain))
	_, compiled, err := NormalizeAndCompile(server.URL, "global", chain)
	require.NoError(t, err)
	// Truncate the prompt projection while the downstream guardrail sees the full message.
	compiled.Request[1].MaxRequestBytes = 4

	// Fill a 256-byte window and its 128-byte lookahead, splitting the email at the window boundary.
	prefix, suffix := strings.Repeat("!", 253), strings.Repeat("b", 120)
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages json.RawMessage `json:"messages"`
			Stream   bool            `json:"stream"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			return
		}
		assert.Equal(t, "dept-a", r.Header.Get("X-Tenant"))
		assert.JSONEq(t, `[{"role":"system","content":"follow policy"},{"role":"user","content":"contact a***@example.com card ****-****-****-1111"}]`, string(req.Messages))
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\ndata: [DONE]\n\n", prefix+"alice@example.com"+suffix)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"reply alice@example.com 4111-1111-1111-1111"},"finish_reason":"stop"}]}`)
	}))
	defer kong.Close()

	var opts callout.Options
	o, err := proxy.ParseOptions([]string{"--callout-allow-cidrs=127.0.0.1/32", "--sse-keepalive-seconds=0"}, &opts)
	require.NoError(t, err)
	store := &state.Store{}
	require.NoError(t, store.Apply(state.ConfigReplaceEvent(state.ConfigSnapshot{
		Kong: kong.URL, Policies: map[string]state.PolicyChain{"global": compiled},
	})))
	app := proxy.NewServer(o, store)
	app.Plugins = append(app.Plugins, callout.New(opts).Factory())

	post := func(stream bool) *httptest.ResponseRecorder {
		t.Helper()
		body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"contact alice@example.com card 4111-1111-1111-1111"}],"stream":%t}`, stream)
		req := httptest.NewRequest(http.MethodPost, "/workspace/ws/endpoint/ep/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return rec
	}

	chat := protocol.Codecs()[protocol.OpenAIChat]
	reply, err := chat.DecodeResponse(post(false).Body.Bytes())
	require.NoError(t, err)
	require.Len(t, reply.Blocks, 1)
	require.Equal(t, "reply a***@example.com ****-****-****-1111", reply.Blocks[0].Text)

	var text strings.Builder
	decoder := chat.NewStreamDecoder()
	err = protocol.ScanSSE(post(true).Body, func(frame protocol.Frame) error {
		return decoder.Push(frame, func(event protocol.Event) error {
			require.Empty(t, event.Err)
			text.WriteString(event.Delta.Text)
			return nil
		})
	})
	require.NoError(t, err)
	require.NoError(t, decoder.Finish())
	require.Equal(t, prefix+"a***@example.com"+suffix, text.String())
}
