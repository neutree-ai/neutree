package callout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func testClient(t *testing.T, r *Runtime, s *httptest.Server, id string) *Client {
	t.Helper()
	// Use the test server's trusted TLS client. DNS restrictions are exercised separately.
	r.http.Transport = s.Client().Transport
	c, err := r.Client(id, state.PolicyItem{ID: id, URL: s.URL, MaxInflight: 1})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func TestBreakerProbeAndRecovery(t *testing.T) {
	var hits atomic.Int32
	probe, release := make(chan struct{}), make(chan struct{})
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n <= 5 {
			w.WriteHeader(502)
			return
		}
		if n == 6 {
			close(probe)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		io.WriteString(w, `{"decision":"deny","deny":{"code":"iam_denied"}}`)
	}))
	defer s.Close()
	c := testClient(t, NewRuntime(NetworkOptions{}), s, "p")
	c.item.MaxInflight = 4
	invoke := func() error { _, err := c.Do(context.Background(), Request{Stage: "request"}, nil); return err }
	for i := 0; i < 5; i++ {
		if err := invoke(); !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
	}
	if err := invoke(); !errors.Is(err, ErrOpen) || hits.Load() != 5 {
		t.Fatal(err, hits.Load())
	}
	c.gate.Lock()
	c.gate.reopen = time.Now()
	c.gate.Unlock()
	done := make(chan error, 1)
	go func() { done <- invoke() }()
	select {
	case <-probe:
	case <-time.After(time.Second):
		t.Fatal("probe never reached service")
	}
	err := invoke()
	close(release)
	if !errors.Is(err, ErrOpen) {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := invoke(); err != nil || hits.Load() != 7 {
		t.Fatal(err, hits.Load())
	}
}

func TestConfirmedDenyIsNormalizedWithoutBreakerFailure(t *testing.T) {
	message := strings.Repeat("界", 200)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body, _ := json.Marshal(Response{
			Decision: DecisionDeny,
			Deny:     &Deny{HTTPStatus: 422, Code: "bad/code", Message: message},
		})
		_, _ = w.Write(body)
	}))
	defer s.Close()

	c := testClient(t, NewRuntime(NetworkOptions{}), s, "p")
	out, err := c.Do(context.Background(), Request{}, nil)
	if err != nil || out.Decision != DecisionDeny || out.Deny == nil {
		t.Fatalf("Do() = %+v, %v", out, err)
	}
	if out.Deny.HTTPStatus != http.StatusForbidden || out.Deny.Code != "policy_denied" || len(out.Deny.Message) > 512 {
		t.Fatalf("deny was not normalized: %+v", out.Deny)
	}
	c.gate.Lock()
	defer c.gate.Unlock()
	if c.gate.failures != 0 {
		t.Fatalf("confirmed deny polluted breaker: %d failures", c.gate.failures)
	}
}

func TestConcurrencyDoesNotTripBreaker(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-entered:
		default:
			close(entered)
		}
		select {
		case <-release:
			io.WriteString(w, `{"decision":"allow"}`)
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	for _, global := range []bool{false, true} {
		limit := 2
		if global {
			limit = 1
		}
		rt := NewRuntime(NetworkOptions{MaxInflightTotal: limit})
		a := testClient(t, rt, s, "a")
		b := a
		if global {
			b = testClient(t, rt, s, "b")
		}
		entered, release = make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() { _, err := a.Do(context.Background(), Request{}, nil); done <- err }()
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("service never entered")
		}
		for i := 0; i < 6; i++ {
			if _, err := b.Do(context.Background(), Request{}, nil); !errors.Is(err, ErrBusy) {
				t.Fatal(err)
			}
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, err := b.Do(context.Background(), Request{}, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCalloutAdmissionPrecedesPayloadEncoding(t *testing.T) {
	c, err := NewRuntime(NetworkOptions{}).Client("p", state.PolicyItem{URL: "https://policy.example", MaxInflight: 1})
	if err != nil {
		t.Fatal(err)
	}
	generation, err := c.gate.enter(c.item.MaxInflight)
	if err != nil {
		t.Fatal(err)
	}
	defer c.gate.leave(generation, false, false)

	_, err = c.Do(context.Background(), Request{Principal: func() {}}, nil)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("Do() error = %v, want %v", err, ErrBusy)
	}
}

func TestCalloutLocalEncodingFailurePreservesBreaker(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		reopen   time.Time
	}{
		{name: "closed", failures: 4},
		{name: "half-open", failures: 5, reopen: time.Now().Add(-time.Second)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewRuntime(NetworkOptions{}).Client("p", state.PolicyItem{URL: "https://policy.example", MaxInflight: 2})
			if err != nil {
				t.Fatal(err)
			}
			g := c.gate
			g.failures, g.reopen = tc.failures, tc.reopen

			_, err = c.Do(context.Background(), Request{Principal: func() {}}, nil)
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("Do() error = %v, want %v", err, ErrUnavailable)
			}
			if g.active != 0 || g.probing || g.failures != tc.failures || !g.reopen.Equal(tc.reopen) {
				t.Errorf("after local failure: active=%d probing=%t failures=%d reopen=%v", g.active, g.probing, g.failures, g.reopen)
			}
			if tc.reopen.IsZero() {
				return
			}

			generation, err := g.enter(c.item.MaxInflight)
			if err != nil {
				t.Fatalf("next probe rejected: %v", err)
			}
			defer g.leave(generation, false, true)
			if !g.probing {
				t.Error("next request did not acquire the probe")
			}
			if _, err := g.enter(c.item.MaxInflight); !errors.Is(err, ErrOpen) {
				t.Fatalf("concurrent enter() error = %v, want %v", err, ErrOpen)
			}
		})
	}
}

func TestResponseFailures(t *testing.T) {
	for _, mode := range []string{"redirect", "status", "bad decision", "invalid mutations", "revision"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int32
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				switch mode {
				case "redirect":
					http.Redirect(w, r, "/elsewhere", 302)
				case "status":
					w.WriteHeader(201)
				case "bad decision":
					io.WriteString(w, `{"decision":"ok"}`)
				default:
					io.WriteString(w, `{"decision":"allow"}`)
				}
			}))
			defer s.Close()
			c := testClient(t, NewRuntime(NetworkOptions{}), s, "p")
			if mode == "revision" {
				c.item.RequiredRevision = "v3"
			}
			_, err := c.Do(context.Background(), Request{}, func(Response) error {
				if mode == "invalid mutations" {
					return ErrUnavailable
				}
				return nil
			})
			wantFailures := 1
			if mode == "invalid mutations" {
				wantFailures = 0
			}
			if !errors.Is(err, ErrUnavailable) || hits.Load() != 1 || c.gate.failures != wantFailures {
				t.Fatal(err, hits.Load(), c.gate.failures)
			}
		})
	}
}

func TestCalloutResponseLimit(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		ok   bool
	}{
		{name: "over 64 KiB", size: 70 << 10, ok: true},
		{name: "over 512 KiB", size: (512 << 10) + 1, ok: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := `{"decision":"allow","padding":"` + strings.Repeat("x", tc.size) + `"}`
				io.WriteString(w, body)
			}))
			defer s.Close()

			c := testClient(t, NewRuntime(NetworkOptions{}), s, "p")
			_, err := c.Do(context.Background(), Request{}, nil)
			if tc.ok && err != nil || !tc.ok && !errors.Is(err, ErrUnavailable) {
				t.Fatalf("Do() error = %v, want valid = %v", err, tc.ok)
			}
		})
	}
}

func TestCalloutCapacityLimitsFollowStageBudgets(t *testing.T) {
	rt := NewRuntime(NetworkOptions{MaxInflightTotal: 321})
	tr, ok := rt.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T", rt.http.Transport)
	}
	if tr.MaxIdleConns != 321 || tr.MaxIdleConnsPerHost != 321 || tr.MaxConnsPerHost != 321 {
		t.Fatalf("transport limits = %d/%d/%d", tr.MaxIdleConns, tr.MaxIdleConnsPerHost, tr.MaxConnsPerHost)
	}

	large := strings.Repeat("x", 600<<10)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/response" {
			var payload ResponsePayload
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Blocks) != 1 || payload.Blocks[0].Text != large {
				t.Errorf("incomplete response sent for review: blocks=%d err=%v", len(payload.Blocks), err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"decision":"allow","padding":"`+large+`"}`)
			return
		}
		io.WriteString(w, `{"decision":"allow"}`)
	}))
	defer s.Close()
	rt.http.Transport = s.Client().Transport
	item := state.PolicyItem{ID: "p", URL: s.URL + "/request", Input: state.InputConversation, MaxRequestBytes: 600 << 10}
	c, err := rt.Client("p", item)
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Stage: state.StageRequest, RequestPayload: &RequestPayload{Messages: []Message{{Role: "user", Parts: []MessagePart{{Text: large}}}}}}
	if _, err := c.Do(context.Background(), request, nil); err != nil {
		t.Fatalf("conversation request over old 512 KiB limit failed: %v", err)
	}
	rich := strings.Repeat("<>&", 200<<10)
	if _, err := c.Do(context.Background(), Request{Stage: state.StageRequest, RequestPayload: &RequestPayload{Messages: []Message{{Role: "user", Parts: []MessagePart{{Text: rich}}}}}}, nil); err != nil {
		t.Fatalf("HTML-heavy conversation request exceeded packet budget: %v", err)
	}
	responseClient, err := rt.Client("response", state.PolicyItem{ID: "response", URL: s.URL + "/response"})
	if err != nil {
		t.Fatal(err)
	}
	response := Request{Stage: state.StageResponse, ResponsePayload: &ResponsePayload{Blocks: []Block{{Type: blockText, Text: large}}}}
	if _, err := responseClient.Do(context.Background(), response, nil); err != nil {
		t.Fatalf("response over old 512 KiB limit failed: %v", err)
	}
}

func TestCalloutParamsAreOmittedAndForwarded(t *testing.T) {
	want := json.RawMessage(`{"tenant":"ws-a"}`)
	received := make(chan json.RawMessage, 1)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		received <- payload.Params
		io.WriteString(w, `{"decision":"allow"}`)
	}))
	defer s.Close()

	rt := NewRuntime(NetworkOptions{})
	rt.http.Transport = s.Client().Transport
	c, err := rt.Client("p", state.PolicyItem{ID: "p", URL: s.URL, Params: want})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Do(context.Background(), Request{}, nil); err != nil {
		t.Fatal(err)
	}
	if got := <-received; !bytes.Equal(got, want) {
		t.Fatalf("params = %s, want %s", got, want)
	}

	b, err := json.Marshal(Request{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(`"params"`)) {
		t.Fatalf("unset params was serialized: %s", b)
	}
}
func TestNetworkRestrictions(t *testing.T) {
	cfg := NetworkOptions{DenyCIDRs: []string{"192.0.2.0/24"}}
	for _, address := range []string{"localhost:443", "127.0.0.1:80", "[::1]:443", "169.254.169.254:80", "192.0.2.2:443", "0.0.0.0:80"} {
		_, err := restrictedDialer(cfg)(context.Background(), "tcp", address)
		if err == nil || !strings.Contains(err.Error(), "restricted") {
			t.Fatal(address, err)
		}
	}
	rt := NewRuntime(cfg)
	for _, endpoint := range []string{"ftp://iam.internal/check", "file://iam.internal/check"} {
		if _, err := rt.Client("scope/p", state.PolicyItem{URL: endpoint}); !errors.Is(err, ErrUnavailable) {
			t.Fatal(endpoint, err)
		}
	}
	for _, tc := range []struct{ cidr, address string }{{"127.0.0.1/32", "127.0.0.1:1"}, {"::1/128", "[::1]:1"}} {
		_, err := restrictedDialer(NetworkOptions{AllowCIDRs: []string{tc.cidr}})(context.Background(), "tcp", tc.address)
		if err != nil && strings.Contains(err.Error(), "restricted") {
			t.Fatalf("explicit loopback allow was rejected for %s: %v", tc.address, err)
		}
	}
	if _, err := restrictedDialer(NetworkOptions{AllowCIDRs: []string{"127.0.0.1/32"}, DenyCIDRs: []string{"127.0.0.1/32"}})(context.Background(), "tcp", "127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "restricted") {
		t.Fatalf("deny CIDR did not override loopback allow: %v", err)
	}
}

func TestTrustedHostValidation(t *testing.T) {
	for _, addr := range []string{"", "neutree-callout:8090", "service.local.:1", "10.96.0.1:65535", "[fd00::1]:8090"} {
		if err := (NetworkOptions{TrustedHost: addr}).Validate(); err != nil {
			t.Errorf("valid address %q: %v", addr, err)
		}
	}
	for _, addr := range []string{
		"callout", ":8090", "callout:", "callout:0", "callout:65536", "callout:http",
		"http://callout:8090", "bad host:80", "host/path:80", "host?q:80", "host#x:80", "user@host:80", "[fd00::1%eth0]:80",
	} {
		if err := (NetworkOptions{TrustedHost: addr}).Validate(); err == nil {
			t.Errorf("accepted invalid address %q", addr)
		}
	}
}

func TestTrustedHostAddressFilter(t *testing.T) {
	var opts Options
	_, err := proxy.ParseOptions([]string{
		"--callout-trusted-host=callout:8090",
		"--callout-allow-cidrs=10.0.0.0/8,127.0.0.1/32,::1/128",
		"--callout-deny-cidrs=10.96.0.0/12,::1/128",
	}, &opts)
	if err != nil {
		t.Fatal(err)
	}
	filter := newAddressFilter(opts.network())
	for _, tc := range []struct {
		host, port, ip string
		want           bool
	}{
		{"callout", "8090", "10.96.0.5", true},
		{"CALLOUT", "8090", "172.18.0.5", true},
		{"callout", "8090", "fd00::5", true},
		{"other", "8090", "10.96.0.5", false},
		{"callout.", "8090", "172.18.0.5", false},
		{"callout", "8091", "172.18.0.5", false},
		{"callout", "8090", "127.0.0.1", true},
		{"callout", "8090", "127.0.0.2", false},
		{"callout", "8090", "::1", false},
		{"callout", "8090", "169.254.169.254", false},
		{"callout", "8090", "0.0.0.0", false},
		{"callout", "8090", "::", false},
		{"callout", "8090", "ff02::1", false},
		{"callout", "8090", "fd00::5%eth0", false},
		{"callout", "8090", "::ffff:10.96.0.5%eth0", false},
	} {
		allowed := filter(tc.host, tc.port, []netip.Addr{netip.MustParseAddr(tc.ip)})
		if (len(allowed) != 0) != tc.want {
			t.Errorf("%s:%s resolved to %s: allowed = %v, want %t", tc.host, tc.port, tc.ip, allowed, tc.want)
		}
	}
}

func TestNetworkFiltersMixedDNSCandidates(t *testing.T) {
	_, err := restrictedDialer(NetworkOptions{AllowCIDRs: []string{"127.0.0.1/32"}})(context.Background(), "tcp", "localhost:1")
	if err == nil || strings.Contains(err.Error(), "restricted") {
		t.Fatalf("allowed localhost candidate was filtered incorrectly: %v", err)
	}
	_, err = restrictedDialer(NetworkOptions{AllowCIDRs: []string{"192.0.2.1/32"}})(context.Background(), "tcp", "localhost:1")
	if err == nil || !strings.Contains(err.Error(), "restricted") {
		t.Fatalf("fully restricted localhost candidates were allowed: %v", err)
	}
}

func TestHeaderAllowedRejectsAPIKey(t *testing.T) {
	for _, name := range []string{"api-key", "API-KEY"} {
		if HeaderAllowed(name, []string{name}) {
			t.Fatalf("sensitive header %q was allowed", name)
		}
	}
}

func TestHTTPWithCredential(t *testing.T) {
	for _, tc := range []struct{ header, want string }{
		{"", "Authorization"}, {"X-API-Key", "X-API-Key"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			s := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get(tc.want) != "Bearer  test" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				io.WriteString(w, `{"decision":"allow"}`)
			})

			rt := NewRuntime(NetworkOptions{})
			c, err := rt.Client("scope/p", state.PolicyItem{URL: s.URL, Credential: "Bearer  test", CredentialHeader: tc.header})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.Do(context.Background(), Request{}, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}
