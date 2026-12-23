package proxy

import (
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
)

type contractHook struct {
	name    string
	opened  bool
	active  bool
	openErr error
	release *[]string
}

func (h *contractHook) OnStreamEvent(*RequestContext, *protocol.Event, func(protocol.Event) error) error {
	return nil
}
func (h *contractHook) OnStreamEnd(*RequestContext, func(protocol.Event) error) error { return nil }
func (h *contractHook) OnStreamOpen(*RequestContext) (bool, func(), error) {
	h.opened = true
	if h.openErr != nil {
		return false, nil, h.openErr
	}
	return h.active, func() { *h.release = append(*h.release, h.name) }, nil
}
func (h *contractHook) OnComplete(*CompleteContext) {}

type contractOptionBinder struct{ bound, validated bool }

func (b *contractOptionBinder) BindFlags(f *flag.FlagSet) {
	var value bool
	f.BoolVar(&value, "contract-test-flag", false, "contract test")
	b.bound = true
}
func (b *contractOptionBinder) Validate() error { b.validated = true; return nil }

func TestHookContractFlattensOneLevel(t *testing.T) {
	x := exchange{}
	first := &contractHook{active: true, release: new([]string)}
	second := &contractHook{active: true, release: first.release}
	if err := x.initHooks([]Plugin{
		func(*IngressContext) any { return []any{nil, first, second} },
		func(*IngressContext) any { return []any{} },
	}); err != nil {
		t.Fatal(err)
	}
	if len(x.hooks) != 2 || len(x.streamHooks) != 2 || len(x.responseHooks) != 0 {
		t.Fatalf("hooks=%d streams=%d responses=%d", len(x.hooks), len(x.streamHooks), len(x.responseHooks))
	}
	if err := x.appendHook([]any{[]any{first}}); err == nil {
		t.Fatal("nested hook list accepted")
	}
}

func TestStreamOpenHooksDropInactiveAndRollback(t *testing.T) {
	var released []string
	inactive := &contractHook{name: "first", active: false, release: &released}
	active := &contractHook{name: "second", active: true, release: &released}
	x := exchange{}
	if err := x.initHooks([]Plugin{func(*IngressContext) any { return []any{inactive, active} }}); err != nil {
		t.Fatal(err)
	}
	releases, err := x.openStreamHooks()
	if err != nil || len(releases) != 2 || len(x.streamHooks) != 1 || len(x.hooks) != 2 || !inactive.opened || !active.opened {
		t.Fatalf("releases=%d err=%v streams=%d hooks=%d", len(releases), err, len(x.streamHooks), len(x.hooks))
	}
	for i := len(releases) - 1; i >= 0; i-- {
		releases[i]()
	}
	if strings.Join(released, ",") != "second,first" {
		t.Fatalf("release order=%v", released)
	}

	var rolledBack []string
	h1 := &contractHook{name: "h1", active: true, release: &rolledBack}
	h2 := &contractHook{name: "h2", active: true, release: &rolledBack}
	h3 := &contractHook{name: "h3", openErr: errors.New("boom"), release: &rolledBack}
	x2 := exchange{}
	if err := x2.initHooks([]Plugin{func(*IngressContext) any { return []any{h1, h2, h3} }}); err != nil {
		t.Fatal(err)
	}
	if _, err := x2.openStreamHooks(); err == nil || strings.Join(rolledBack, ",") != "h2,h1" {
		t.Fatalf("rollback err=%v order=%v", err, rolledBack)
	}
}

func TestRewriteRequestRefreshesReplayAndPrefix(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"A","messages":[{"role":"user","content":"before"}]}`))
	x := exchange{CompleteContext: CompleteContext{RequestContext: RequestContext{IngressContext: IngressContext{Request: r}}}}
	fields := map[string]json.RawMessage{
		"model":    json.RawMessage(`"B"`),
		"messages": json.RawMessage(`[ {"role":"user","content":"after"} ]`),
	}
	if err := x.RequestContext.RewriteRequest(fields); err == nil {
		t.Fatal("rewrite succeeded before OnRequest")
	}
	x.hooks = []any{uploadHook(func(rc *RequestContext) error { return rc.RewriteRequest(fields) })}
	if err := x.runRequestHooks(); err != nil {
		t.Fatal(err)
	}
	if err := x.RequestContext.RewriteRequest(fields); err == nil {
		t.Fatal("rewrite remained active after OnRequest")
	}
	x.hooks = []any{uploadHook(func(*RequestContext) error { return errors.New("denied") })}
	if err := x.runRequestHooks(); err == nil || x.rewrite != nil {
		t.Fatalf("error path left rewrite active: err=%v", err)
	}
	if x.Model != "B" || x.Request.Header.Get(internal+"Model") != "B" || len(x.replay) == 0 || x.requestIR != nil || x.encodedBody != nil || x.encodedWire != "" {
		t.Fatalf("rewrite state: model=%q header=%q replay=%d", x.Model, x.Request.Header.Get(internal+"Model"), len(x.replay))
	}
	if ValidModel(" B") || ValidModel("B\n") || !ValidModel("B") {
		t.Fatal("invalid model validation")
	}
}

func TestRecordReservesTraceAndStatistics(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	x := exchange{
		CompleteContext: CompleteContext{RequestContext: RequestContext{IngressContext: IngressContext{
			Request: r,
			AuditAI: Record{"trace": "bad", "statistics": "bad", "policy": Record{"outcome": "allow"}},
		}}},
		started: time.Now(),
	}
	got := x.record()["ai"].(Record)
	if _, ok := got["trace"].(Record); !ok || got["trace"] == "bad" || got["statistics"] == "bad" {
		t.Fatalf("reserved audit fields: %#v", got)
	}
}

func TestTerminalErrorIsNonRetryable(t *testing.T) {
	err := &HTTPError{Terminal: true, Status: 503, Code: "policy_service_unavailable"}
	if !terminalError(err) || terminalError(errors.New("ordinary")) {
		t.Fatal("terminal error classification")
	}
}

func TestOptionBinderAndMetricsWriter(t *testing.T) {
	b := &contractOptionBinder{}
	if _, err := ParseOptions([]string{"--contract-test-flag"}, b); err != nil || !b.bound || !b.validated {
		t.Fatalf("binder: err=%v bound=%v validated=%v", err, b.bound, b.validated)
	}
	s := appFor(t, "http://kong:8000")
	s.MetricsWriters = []func(io.Writer){func(w io.Writer) { _, _ = io.WriteString(w, "contract_metric 1\n") }}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "contract_metric 1") {
		t.Fatal(rec.Body.String())
	}
}
