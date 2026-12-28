package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/neutree-ai/neutree/internal/icp/state"
)

func TestModelListsDelegateUnmarked(t *testing.T) {
	const path = "/workspace/ws/external-endpoint/ep/anthropic/v1/models"
	wire := []byte{0xff, 0, 0xfe}
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != path || r.Header.Get(internal+"Unpacked") != "" || r.Header.Get("kong_apikey") != "" || r.URL.RawQuery != "keep=1" {
			t.Error("invalid relay", r.URL, r.Header)
		}
		w.Header().Set(internal+"From-Upstream", "private")
		w.Write(wire)
	}))
	defer kong.Close()
	app := appFor(t, kong.URL)
	r := httptest.NewRequest(http.MethodGet, path+"?kong_apikey=key&keep=1", bytes.NewReader(wire))
	r.Header.Set(internal+"Unpacked", "1")
	r.Header.Set("kong_apikey", "key")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, r)
	if !bytes.Equal(rec.Body.Bytes(), wire) || rec.Header().Get(internal+"From-Upstream") != "" {
		t.Fatal(rec.Result())
	}
}

func TestEscapedEndpointForwarding(t *testing.T) {
	const prefix = "/workspace/%77s/external-endpoint/%E6%A8%A1%E5%9E%8B"
	kong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.EscapedPath(); got != prefix+"/v1/chat/completions" {
			t.Errorf("Kong received path %q", got)
		}
		var req struct{ Temperature float64 }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Temperature != 0.5 {
			t.Errorf("missing decoded route defaults: %v, %v", req, err)
		}
		io.WriteString(w, `{"choices":[]}`)
	}))
	defer kong.Close()
	app := appFor(t, kong.URL)
	err := app.Store.Apply(state.RouteUpsertEvent("/workspace/ws/external-endpoint/模型", state.Route{ModelDefaults: map[string]map[string]json.RawMessage{"m": {"temperature": json.RawMessage("0.5")}}}))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, post(prefix+"/v1/chat/completions", `{"model":"m"}`))
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
}

func TestRequestRouteCanonicalPaths(t *testing.T) {
	tests := []struct {
		name, path, rawSuffix, cleanSuffix, key, workspace, endpointType, endpointName string
		invalid                                                                        bool
	}{
		{name: "empty", path: "", rawSuffix: "/", cleanSuffix: "/"},
		{name: "root", path: "/", rawSuffix: "/", cleanSuffix: "/"},
		{name: "unmanaged", path: "/v1/models", rawSuffix: "/v1/models", cleanSuffix: "/v1/models"},
		{name: "trailing slash", path: chatPath + "/", rawSuffix: "/v1/chat/completions/", cleanSuffix: "/v1/chat/completions/", key: "/workspace/ws/endpoint/ep", workspace: "ws", endpointType: "endpoint", endpointName: "ep"},
		{name: "encoded prefix", path: "/%77orkspace/s/%65xternal-endpoint/%E6%A8%A1%E5%9E%8B/v1/%63hat/completions", rawSuffix: "/v1/%63hat/completions", cleanSuffix: "/v1/chat/completions", key: "/workspace/s/external-endpoint/模型", workspace: "s", endpointType: "external-endpoint", endpointName: "模型"},
		{name: "empty segment", path: "/workspace/ws/endpoint/ep//v1/chat/completions", invalid: true},
		{name: "duplicate trailing slash", path: chatPath + "//", invalid: true},
		{name: "dot segment", path: "/workspace/ws/endpoint/ep/../v1/chat/completions", invalid: true},
		{name: "encoded slash", path: "/workspace/ws/endpoint/a%2Fb/v1/chat/completions", invalid: true},
		{name: "encoded nul", path: "/workspace/ws/endpoint/ep/v1/chat/%00completions", invalid: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, clean, key, workspace, endpointType, endpointName, err := requestRoute(tt.path)
			if tt.invalid {
				if err == nil || key != "" {
					t.Fatalf("requestRoute(%q) = raw=%q clean=%q key=%q err=%v", tt.path, raw, clean, key, err)
				}
				return
			}
			if err != nil || raw != tt.rawSuffix || clean != tt.cleanSuffix || key != tt.key || workspace != tt.workspace || endpointType != tt.endpointType || endpointName != tt.endpointName {
				t.Fatalf("requestRoute(%q) = raw=%q clean=%q key=%q workspace=%q type=%q endpoint=%q err=%v", tt.path, raw, clean, key, workspace, endpointType, endpointName, err)
			}
		})
	}
}
