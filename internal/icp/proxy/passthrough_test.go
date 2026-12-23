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
