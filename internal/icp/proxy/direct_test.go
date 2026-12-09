package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectFailover(t *testing.T) {
	for _, tc := range []struct {
		name, primary, backup, condition string
		status                           int
		frame                            string
		hops                             int
	}{
		{"rate limit", "anthropic.messages", "openai.chat", "http_429", 429, "", 2},
		{"unavailable", "anthropic.messages", "openai.responses", "http_503", 503, "", 2},
		{"overloaded before commit", "anthropic.messages", "openai.chat", "http_503", 200, "overloaded_error", 2},
		{"rate event before commit", "anthropic.messages", "openai.responses", "http_429", 200, "rate_limit_error", 2},
		{"same wire new alias", "openai.chat", "openai.chat", "http_503", 503, "", 2},
		{"three attempts", "anthropic.messages", "openai.responses", "http_503", 503, "", 3},
		{"first body timeout", "anthropic.messages", "openai.chat", "timeout", 200, "", 2},
		{"no retry budget", "anthropic.messages", "openai.chat", "http_503", 503, "", 1},
		{"excluded status", "anthropic.messages", "openai.chat", "http_429", 503, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := appFor(t, Front, "http://unused.invalid")
			directTestKey(t, app)

			quotaCase := tc.name == "overloaded before commit"
			if quotaCase {
				key := *app.Store.Config().LookupAPIKey("client")
				key.Concurrency, key.RPS, key.RPM = 1, 10, 10
				key.TokenQuota = &state.TokenQuota{Limit: 3}
				key.AllowedModels = []state.AllowedModel{{Model: "alias", Type: "external"}}
				require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(key.ID, key)))
				require.NoError(t, app.Store.ApplyQuota(state.QuotaSnapshotEvent(map[state.QuotaBucket]int64{{KeyID: key.ID}: 3})))
			}
			if tc.condition == "timeout" {
				app.Options.First = 250 * time.Millisecond
			}
			records := make(chan chainRecord, 4)
			vector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var rec chainRecord
				if assert.NoError(t, json.NewDecoder(r.Body).Decode(&rec)) {
					records <- rec
				}
			}))
			defer vector.Close()
			app.Sink = NewVectorSink(vector.URL, 4)
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(calls.Add(1))
				var body map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, fmt.Sprintf("engine-%d", n), body["model"])
				assert.Equal(t, fmt.Sprintf("Bearer target-%d", n), r.Header.Get("Authorization"))
				assert.Empty(t, r.Header.Get("X-Api-Key"))
				assert.Equal(t, "ok=yes", r.URL.RawQuery)
				for k := range r.Header {
					assert.False(t, strings.HasPrefix(strings.ToLower(k), "x-neutree-internal-"))
				}
				w.Header().Set(internal+"Consumer-Id", "not-authoritative")
				w.Header().Set("Content-Type", jsonMediaType)
				wire := tc.primary
				if n > 1 {
					wire = tc.backup
				}
				base := "/v1"
				if n > 1 {
					base = "/provider/v2"
				}
				switch wire {
				case "anthropic.messages":
					assert.Equal(t, base+"/messages", r.URL.Path)
					assert.NotEmpty(t, r.Header.Get("Anthropic-Version"))
				case "openai.responses":
					assert.Equal(t, base+"/responses", r.URL.Path)
					assert.Contains(t, body, "input")
					assert.Empty(t, r.Header.Get("Anthropic-Version"))
				case "openai.chat":
					assert.Equal(t, base+"/chat/completions", r.URL.Path)
					assert.Contains(t, body, "messages")
					assert.Empty(t, r.Header.Get("Anthropic-Version"))
				}
				if n == 1 || n < tc.hops {
					if tc.condition == "timeout" {
						w.(http.Flusher).Flush()
						<-r.Context().Done()
						return
					}
					if tc.frame != "" {
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprintf(w, ": ping\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":%q}}\n\n", tc.frame)
						return
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, `{"error":{"message":"busy"}}`)
					return
				}
				if tc.frame != "" {
					w.Header().Set("Content-Type", "text/event-stream")
					if tc.backup == "openai.chat" {
						fmt.Fprint(w, answerFrame+"data: "+`{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`+"\n\ndata: [DONE]\n\n")
					} else {
						for _, f := range []string{`{"type":"response.output_text.delta","delta":"answer"}`, `{"type":"response.completed","response":{"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`} {
							fmt.Fprintf(w, "data: %s\n\n", f)
						}
					}
				} else if wire == "openai.responses" {
					fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}`)
				} else {
					fmt.Fprint(w, wireReply)
				}
			}))
			defer provider.Close()
			model := state.ModelRoute{Model: "alias", MaxAttempts: 2, RetryableConditions: []string{tc.condition}}
			if tc.name == "no retry budget" {
				model.MaxAttempts = 0
				app.Plugins = append(app.Plugins, func(*RequestContext) any {
					return planAttempt(func(a *Attempt) error { a.CanRetry = true; return nil })
				})
			}
			route := state.Route{EndpointType: "external", Upstreams: map[string]state.Upstream{}}
			for i := 1; i <= max(tc.hops, 2); i++ {
				name := fmt.Sprintf("p%d", i)
				base, wire := "/provider/v2/", tc.backup
				if i == 1 {
					base, wire = "/v1", tc.primary
				}
				route.Upstreams[name] = state.Upstream{Name: name, URL: provider.URL + base, AuthHeader: fmt.Sprintf("Bearer target-%d", i), SupportedProtocols: []string{wire}}
				model.Targets = append(model.Targets, state.ModelTarget{Upstream: name, UpstreamModel: fmt.Sprintf("engine-%d", i), Weight: 1, Priority: i, MaxInflightRequests: 1})
			}
			route.ModelRoutes = []state.ModelRoute{model}
			require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(eePath, route)))
			front := httptest.NewServer(app)
			defer front.Close()
			req, err := http.NewRequest("POST", front.URL+eePath+chatSuffix+"?kong_apikey=client&ok=yes", strings.NewReader(fmt.Sprintf(`{"model":"alias","messages":[{"role":"user","content":"hi"}],"stream":%t}`, tc.frame != "")))
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer client")
			req.Header.Set("X-Api-Key", "client")
			req.Header.Set("Content-Type", jsonMediaType)
			res, err := front.Client().Do(req)
			require.NoError(t, err)
			data, err := io.ReadAll(res.Body)
			res.Body.Close()
			require.NoError(t, err)
			require.EqualValues(t, tc.hops, calls.Load())
			if tc.hops > 1 {
				require.Equal(t, 200, res.StatusCode, string(data))
				require.Contains(t, string(data), "answer")
				require.NotContains(t, string(data), "ping")
				if tc.frame != "" {
					require.Contains(t, string(data), "[DONE]")
				}
			} else {
				require.Equal(t, 503, res.StatusCode)
			}
			if quotaCase {
				denied := post(eePath+chatSuffix, `{"model":"alias"}`)
				denied.Header.Set("X-Api-Key", "client")
				w := httptest.NewRecorder()
				app.ServeHTTP(w, denied)
				require.Equal(t, 429, w.Code)
				require.Contains(t, w.Body.String(), "quota_exceeded")
				require.EqualValues(t, tc.hops, calls.Load())
			}
			require.NoError(t, app.Sink.Drain(context.Background()))
			if quotaCase {
				require.Len(t, records, 2)
			} else {
				require.Len(t, records, 1)
			}
			rec := <-records
			if quotaCase {
				require.Nil(t, (<-records).AI.Statistics)
			}
			require.Equal(t, "test-key", rec.Consumer.ID)
			require.Equal(t, "alias", rec.AI.Trace.RequestModel)
			require.Equal(t, fmt.Sprintf("p%d", tc.hops), rec.AI.Trace.Upstream)
			require.Equal(t, fmt.Sprintf("engine-%d", tc.hops), rec.AI.Trace.UpstreamModel)
			if tc.hops > 1 {
				require.NotNil(t, rec.AI.Statistics)
				require.Equal(t, 3, rec.AI.Statistics.Usage.Total)
			}
		})
	}
}

func directTestKey(t *testing.T, app *Server) {
	t.Helper()
	app.Options.BackendMode = backendDirect
	key := state.APIKey{ID: "test-key", Workspace: "ws", SecretHash: state.HashSecret("client"), CanInvoke: true}
	require.NoError(t, app.Store.Apply(state.APIKeyUpsertEvent(key.ID, key)))
}

func TestDirectDiscoveryAndAvailability(t *testing.T) {
	app := appFor(t, Front, "http://unused.invalid")
	directTestKey(t, app)
	route := state.Route{EndpointType: "external", ModelRoutes: []state.ModelRoute{{Model: "one"}, {Model: "two"}}}
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(eePath, route)))
	invoke := func(r *http.Request, status int) *httptest.ResponseRecorder {
		r.Header.Set("Authorization", "Bearer client")
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, w.Body.String())
		return w
	}
	for _, path := range []string{modelsPath, "/anthropic/v1/models/"} {
		res := invoke(httptest.NewRequest("GET", eePath+path, nil), 200)
		require.NotEmpty(t, res.Result().Header.Get("X-Request-Id"), path)
		var list struct {
			Data   []struct{ ID string }
			First  string `json:"first_id"`
			Last   string `json:"last_id"`
			More   *bool  `json:"has_more"`
			Object string
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &list))
		require.Len(t, list.Data, 2)
		if path == modelsPath {
			require.Equal(t, "list", list.Object)
		} else {
			require.Equal(t, "one", list.First)
			require.Equal(t, "two", list.Last)
			require.NotNil(t, list.More)
			require.False(t, *list.More)
		}
	}
	invoke(post(eePath+chatSuffix, `{"model":"missing"}`), 400)
	invoke(post(eePath+chatSuffix, `{"model":"one"}`), 503)
	require.NoError(t, app.Store.Apply(state.RouteDeleteEvent(eePath)))
	invoke(httptest.NewRequest("GET", eePath+modelsPath, nil), 404)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			assert.Equal(t, "/ws/ep"+chatSuffix, r.URL.Path)
			assert.NotEmpty(t, r.Header.Get(internal+"Prefix-Hash"))
			assert.Equal(t, "client-session", r.Header.Get(internal+"Session"))
			fmt.Fprint(w, wireReply)
			return
		}
		assert.Equal(t, "/ws/ep"+modelsPath, r.URL.Path)
		fmt.Fprint(w, `{"data":[{"id":"backend"}]}`)
	}))
	defer upstream.Close()
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(iePath, state.Route{EndpointType: "internal", TargetURL: upstream.URL + "/ws/ep"})))
	require.Contains(t, invoke(httptest.NewRequest("GET", iePath+"/anthropic/v1/models/", nil), 200).Body.String(), "backend")
	invoke(post(iePath+chatSuffix, `{"model":"m","messages":[{"role":"user","content":"hi"}],"session_id":"client-session"}`), 200)
	upstream.Close()
	invoke(httptest.NewRequest("GET", iePath+modelsPath, nil), 503)
}
func TestTargetCapacityAcrossRouteUpdates(t *testing.T) {
	var leases targetLeases
	r := state.ModelRoute{Model: "m", Targets: []state.ModelTarget{
		{Upstream: "off", Weight: 0}, {Upstream: "primary", Weight: 1, MaxInflightRequests: 1}, {Upstream: "backup", Priority: 1, Weight: 1},
	}}
	pick := func(want string) func() {
		v, release, ok := leases.pick("route", r, map[targetKey]bool{})
		require.True(t, ok)
		require.Equal(t, want, v.Upstream)
		return release
	}
	done := pick("primary")
	r.Targets[1].Weight = 5
	pick("backup")()
	done()
	pick("primary")()
	require.Empty(t, leases.active)
}

func TestDirectMultipartMapping(t *testing.T) {
	app := appFor(t, Front, "")
	directTestKey(t, app)
	target := state.ModelTarget{Upstream: "p", UpstreamModel: "engine", Weight: 1}
	r := state.Route{EndpointType: "external", Upstreams: map[string]state.Upstream{"p": {Name: "p", URL: "http://unused.invalid"}},
		ModelRoutes: []state.ModelRoute{{Model: "alias", Targets: []state.ModelTarget{target}}}}
	require.NoError(t, app.Store.Apply(state.RouteUpsertEvent(eePath, r)))
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	require.NoError(t, m.WriteField("model", "alias"))
	require.NoError(t, m.Close())
	req := httptest.NewRequest("POST", eePath+audioSuffix, &body)
	req.Header.Set("Content-Type", m.FormDataContentType())
	req.Header.Set("Authorization", "Bearer client")
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	require.Equal(t, 400, w.Code)
	require.Contains(t, w.Body.String(), "model mapping")
}

func TestDirectWeightedTargets(t *testing.T) {
	var leases targetLeases
	r := state.ModelRoute{Targets: []state.ModelTarget{{Upstream: "small", Weight: 1}, {Upstream: "large", Weight: 9}}}
	small := 0
	for range 5000 {
		target, release, _ := leases.pick("route", r, map[targetKey]bool{})
		if target.Upstream == "small" {
			small++
		}
		release()
	}
	require.InDelta(t, 500, small, 150)
}
