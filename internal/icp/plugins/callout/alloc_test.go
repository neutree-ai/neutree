//go:build !race

package callout

import (
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/alloctest"
	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

// TestConversationPolicyAllocations bounds what two request policies add to a long conversation.
// They share one projection, and each sends its own payload. The room is half a copy of the body;
// another projection adds more than two.
func TestConversationPolicyAllocations(t *testing.T) {
	const usual = 8.6
	raw, _ := largeConversationFixture(t, 200, 500)
	env, err := protocol.Inspect(raw)
	if err != nil {
		t.Fatal(err)
	}
	policy := state.PolicyItem{ID: "a", URL: "http://policy.invalid", Input: state.InputConversation}
	other := policy
	other.ID = "b"
	cfg := &state.ConfigSnapshot{Policies: map[string]state.PolicyChain{"global": {Request: []state.PolicyItem{policy, other}}}}
	rt := NewRuntime(NetworkOptions{})
	rt.http.Transport = allowTransport{}
	size, _ := alloctest.Measure(func() {
		rc := proxy.RequestContext{Envelope: env, Model: env.Model}
		rc.IngressContext = proxy.IngressContext{Request: post(chatPath, ""), Wire: protocol.OpenAIChat}
		for _, hook := range newHooks(cfg, rt, &rc.IngressContext, &Metrics{}) {
			if err := hook.(proxy.RequestHook).OnRequest(&rc); err != nil {
				t.Fatal(err)
			}
		}
	})
	if bodies := size / float64(len(raw)); bodies > usual+0.5 {
		t.Errorf("allocated %.2f times the body, usually %.1f", bodies, usual)
	}
}
