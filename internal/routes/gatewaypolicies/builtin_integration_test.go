package gatewaypolicies

import (
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"testing"

	"github.com/neutree-ai/neutree/internal/calloutbuiltin"
	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestCompiledPolicyRoundTripsThroughCalloutRuntime(t *testing.T) {
	server := localCalloutServer(t)
	guard := intentItem{
		ID:      "guard",
		Builtin: builtinContentGuardrail,
		Config:  json.RawMessage(`{"pii_types":["cn_phone"],"pii_action":"mask"}`),
	}
	_, compiled, err := NormalizeAndCompile(server.URL, "global", apiChain[intentItem]{
		Request:        []intentItem{guard},
		Response:       []intentItem{guard},
		ResponseStream: []intentItem{guard},
	})
	if err != nil {
		t.Fatal(err)
	}
	streamPolicy := compiled.ResponseStream[0]
	if streamPolicy.WindowBytes != 256 || streamPolicy.HoldbackBytes != 128 || streamPolicy.ContextTailBytes != 128 || streamPolicy.WindowMaxWaitMS != 80 {
		t.Fatalf("unexpected compiled stream policy: %+v", streamPolicy)
	}

	host, _, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	runtime := callout.NewRuntime(callout.NetworkOptions{AllowCIDRs: []string{host + "/32"}})
	client, err := runtime.Client("guard", compiled.Request[0])
	if err != nil {
		t.Fatal(err)
	}
	var requestMutation map[string]json.RawMessage
	_, err = client.Do(context.Background(), callout.Request{
		APIVersion: "v1", Stage: state.StageRequest,
		RequestPayload: &callout.RequestPayload{Messages: []callout.Message{{Parts: []callout.MessagePart{{ID: 0, Text: "call 13800138000"}}}}},
	}, func(response callout.Response) error {
		requestMutation = response.Mutations
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if requestMutation["messages"] == nil {
		t.Fatal("compiled request policy returned no message mutation")
	}

	streamClient, err := runtime.Client("guard-stream", streamPolicy)
	if err != nil {
		t.Fatal(err)
	}
	streamResponse, err := streamClient.Do(context.Background(), callout.Request{
		APIVersion: "v1", Stage: state.StageResponseStream,
		StreamPayload: &callout.StreamPayload{Window: &callout.StreamWindow{Text: "prefix138", Lookahead: "00138000"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var replacement string
	if err := json.Unmarshal(streamResponse.Mutations["text"], &replacement); err != nil {
		t.Fatal(err)
	}
	if replacement != "prefix138****8000" {
		t.Fatalf("stream replacement = %q", replacement)
	}
}

func localCalloutServer(t *testing.T) *httptest.Server {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range addrs {
		ip, _, err := net.ParseCIDR(address.String())
		if err != nil || ip.To4() == nil || !ip.IsGlobalUnicast() {
			continue
		}
		listener, err := net.Listen("tcp4", net.JoinHostPort(ip.String(), "0"))
		if err != nil {
			continue
		}
		server := httptest.NewUnstartedServer(calloutbuiltin.Handler())
		server.Listener.Close()
		server.Listener = listener
		server.Start()
		t.Cleanup(server.Close)
		return server
	}
	t.Fatal("callout integration requires a non-loopback IPv4 interface")
	return nil
}
