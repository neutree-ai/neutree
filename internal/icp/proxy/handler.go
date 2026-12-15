package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/router"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type Server struct {
	Options        Options
	Store          *state.Store
	Runtime        *state.RuntimeTable
	Pickers        router.Registry
	Codecs         map[protocol.ID]protocol.Codec
	Observers      map[protocol.ID]protocol.Observer
	Sink           UsageSink
	Plugins        []Plugin
	MetricsWriters []func(io.Writer)
	PodsReady      func() bool
	Draining       atomic.Bool
	spillSlots     chan struct{}
	transport      *http.Transport
	leases         targetLeases
}

func NewServer(o Options, s *state.Store, t *state.RuntimeTable) *Server {
	if o.MultipartPrefixLimit <= 0 {
		o.MultipartPrefixLimit = 64 << 20
	}

	if o.MultipartSpillSlots <= 0 {
		o.MultipartSpillSlots = 16
	}

	if o.MultipartModelTimeout <= 0 {
		o.MultipartModelTimeout = 60 * time.Second
	}

	dialer := net.Dialer{Timeout: o.Dial, KeepAlive: 30 * time.Second}

	return &Server{
		Options: o, Store: s, Runtime: t, spillSlots: make(chan struct{}, o.MultipartSpillSlots),
		Observers: protocol.Observers(), Pickers: router.NewRegistry(), Codecs: protocol.Codecs(),
		transport: &http.Transport{
			DialContext: dialer.DialContext, ResponseHeaderTimeout: o.First, DisableCompression: true,
			MaxIdleConnsPerHost: 100, IdleConnTimeout: 90 * time.Second,
		},
	}
}

const errorType = "error"
const jsonMediaType = "application/json"

type HTTPError struct {
	Terminal      bool
	Status        int
	Code, Message string
	Header        http.Header
}

func (f *HTTPError) Error() string { return f.Message }
func bad(err error) error {
	var unsupported *protocol.UnsupportedError
	if errors.As(err, &unsupported) {
		return &HTTPError{Status: 400, Code: "unsupported_feature", Message: err.Error()}
	}

	return &HTTPError{Status: 400, Code: "invalid_request_error", Message: err.Error()}
}
func (x *exchange) fail(w http.ResponseWriter, err error) {
	var typed *HTTPError
	if errors.Is(x.Request.Context().Err(), context.DeadlineExceeded) && x.downstream.Err() == nil && !errors.As(err, &typed) {
		err = context.DeadlineExceeded
	}

	x.Err = err
	if x.committed {
		return
	}

	f := &HTTPError{Status: 502, Code: "upstream_error", Message: "upstream request failed"}

	switch {
	case errors.As(err, &typed):
		f = typed
	case errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err):
		f = &HTTPError{Status: 504, Code: "upstream_timeout", Message: "upstream timed out"}
	case errors.Is(err, router.ErrNoBackend):
		f = &HTTPError{Status: 503, Code: "no_backend", Message: err.Error()}
	}

	for k, values := range f.Header {
		for _, v := range values {
			w.Header().Add(k, v)
		}
	}

	cleanHop(w.Header())
	cleanInternal(w.Header())
	w.Header().Del("Content-Length")
	w.Header().Set("Content-Type", jsonMediaType)
	w.Header().Set("X-Request-Id", x.ID)
	w.WriteHeader(f.Status)
	x.Status = f.Status
	b := protocol.ErrorEnvelope(x.Wire, f.Status, f.Code, f.Message)
	x.captureResponse(b)
	_, _ = w.Write(b)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" {
		if s.Draining.Load() || s.Store.Config() == nil || s.PodsReady != nil && !s.PodsReady() {
			http.Error(w, "not ready", 503)
			return
		}

		w.Header().Set("Content-Type", jsonMediaType)

		if _, err := io.WriteString(w, `{"status":"healthy"}`); err != nil {
			panic(http.ErrAbortHandler)
		}

		return
	}

	if r.URL.Path == "/metrics" {
		s.metrics(w)
		return
	}

	if s.Store.Config() == nil {
		http.Error(w, "not ready", 503)
		return
	}

	out, done := workingRequest(w, r, s.Options.Total)
	defer done()

	x := exchange{RequestContext: RequestContext{Request: out, Config: s.Store.Config(), ID: uuid.NewString()}, started: time.Now(), downstream: r.Context()}
	x.RequestContext.rewrite = x.RewriteRequest
	w.Header().Set("X-Request-Id", x.ID)

	if s.Options.Mode == Cluster {
		readAffinity(out.Header, &x.Signals)
	}

	if s.Options.Direct() {
		x.APIKey = x.Config.LookupAPIKey(directCredential(out))
		out.Header.Del("Authorization")
		out.Header.Del("X-Api-Key")

		x.AuditRequired = true
	}

	cleanHop(out.Header)
	cleanInternal(out.Header)

	path := r.URL.EscapedPath()
	suffix, key, endpoint, pathErr := requestRoute(s.Options.Mode, path)
	x.Wire = protocol.Detect(suffix)
	x.Signals.Endpoint = endpoint
	x.RouteKey = key
	x.PathSuffix = suffix

	if parts := strings.Split(key, "/"); len(parts) >= 5 {
		x.Workspace, x.EndpointType, x.EndpointName = parts[2], parts[3], parts[4]
	}

	media, params, _ := mime.ParseMediaType(out.Header.Get("Content-Type"))

	if s.Options.Mode == Front && out.Method == http.MethodPost && key != "" {
		// Multipart and native media endpoints expose usage without a conversational codec.
		nativeMedia := strings.HasPrefix(suffix, "/v1/images/") || strings.HasPrefix(suffix, "/v1/audio/")
		x.managed = x.Wire != "" || media == "multipart/form-data" || media == jsonMediaType && nativeMedia
	}

	defer x.complete(s.Sink)

	if pathErr != nil {
		x.fail(w, pathErr)
		return
	}

	// Scrub before plugin factories run, but let completion hooks observe a rejected query.
	var queryErr error

	out.URL.RawQuery, queryErr = scrubQuery(out.URL.RawQuery)
	out.RequestURI = out.URL.RequestURI()

	if err := x.initHooks(s.Plugins); err != nil {
		x.fail(w, err)
		return
	}

	if queryErr != nil {
		x.fail(w, bad(queryErr))
		return
	}

	if err := x.runIngress(); err != nil {
		x.fail(w, err)
		return
	}

	if s.Options.Mode == Cluster {
		if suffix == "/health" {
			if len(s.Runtime.View(endpoint, time.Now()).Pods) == 0 {
				x.Status = 404

				http.NotFound(w, out)

				return
			}

			x.Status = 200
			if _, err := io.WriteString(w, `{"status":"healthy"}`); err != nil {
				x.Err = err

				panic(http.ErrAbortHandler)
			}

			return
		}

		if out.Method == "GET" && strings.TrimSuffix(suffix, "/") == modelsPath {
			x.Status = s.models(w, out, endpoint)
			return
		}
	}

	s.forward(w, out, &x, path, suffix, key, media, params["boundary"])
}

func ValidModel(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && strings.IndexFunc(s, func(r rune) bool { return r < 32 || r == 127 }) < 0
}

func (rc *RequestContext) RewriteRequest(fields map[string]json.RawMessage) error {
	if rc.rewrite == nil {
		return errors.New("request rewrite unavailable")
	}

	return rc.rewrite(fields)
}

func (x *exchange) RewriteRequest(fields map[string]json.RawMessage) error {
	raw, err := json.Marshal(fields)
	if err != nil {
		return err
	}

	env, err := protocol.Inspect(raw)
	if err != nil {
		return err
	}

	if !ValidModel(env.Model) {
		return errors.New("invalid model field")
	}

	x.Envelope, x.Model = env, env.Model
	x.Signals.HasPrefix, x.Signals.PrefixHash = env.HasPrefix, env.PrefixHash
	x.replay, x.requestIR, x.encodedBody, x.encodedWire, x.encodedModel = raw, nil, nil, "", ""
	x.Request.Header.Set(internal+"Model", x.Model)

	return nil
}

func requestRoute(mode, path string) (suffix, key, endpoint string, err error) {
	suffix = path

	if mode == Cluster {
		parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 3)
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return "", "", "", &HTTPError{Status: 404, Code: "not_found", Message: "missing endpoint"}
		}

		endpoint, err = url.PathUnescape(parts[0] + "/" + parts[1])

		suffix = "/"
		if len(parts) == 3 {
			suffix += parts[2]
		}
	} else {
		p := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 5)
		if len(p) == 5 && p[0] == "workspace" && (p[2] == "endpoint" || p[2] == "external-endpoint") {
			suffix = "/" + p[4]

			p[1], err = url.PathUnescape(p[1])
			if err == nil {
				p[3], err = url.PathUnescape(p[3])
			}

			endpoint = p[1] + "/" + p[3]
			key = "/" + strings.Join(p[:4], "/")
		}
	}

	if err != nil {
		return suffix, "", "", bad(err)
	}

	return suffix, key, endpoint, nil
}

func (s *Server) forward(w http.ResponseWriter, out *http.Request, x *exchange, path, suffix, routeKey, media, boundary string) {
	var view state.RuntimeView
	passthrough := false

	route := x.Config.Routes[routeKey]
	direct := s.Options.Direct()

	if s.Options.Mode == Cluster {
		view = s.Runtime.View(x.Signals.Endpoint, time.Now())
		if len(view.Pods) == 0 {
			x.fail(w, router.ErrNoBackend)
			return
		}

		passthrough = view.Pods[0].Passthrough
		path = suffix
	}

	if err := s.prepare(w, x, out, media, boundary, passthrough); err != nil {
		x.fail(w, err)
		return
	}

	if out.Body != nil {
		defer out.Body.Close()
	}

	for _, h := range x.hooks {
		hook, ok := h.(RequestHook)
		if !ok {
			continue
		}

		if err := hook.OnRequest(&x.RequestContext); err != nil {
			x.fail(w, err)
			return
		}
	}

	if x.managed {
		x.observer = s.Observers[x.Wire]
		if x.observer == nil {
			x.observer = protocol.RawJSONObserver{}
		}

		out.Header.Set("X-Request-Id", x.ID)
		out.Header.Set(internal+"Unpacked", "1")
		out.Header.Set(internal+"Model", x.Model)

		stream := "0"
		if x.Envelope.Stream {
			stream = "1"
		}

		out.Header.Set(internal+"Stream", stream)
		writeAffinity(out.Header, x.Signals)

		out.Header.Set("Accept-Encoding", "identity")
	}

	if direct {
		if err := s.forwardDirect(w, out, x, routeKey, suffix, route); err != nil {
			x.fail(w, err)
		}

		return
	}

	if err := s.dispatch(w, out, x, path, suffix, route, view); err != nil {
		x.fail(w, err)
	}
}

func (s *Server) dispatch(w http.ResponseWriter, out *http.Request, x *exchange, path, suffix string, route state.Route, view state.RuntimeView) error {
	var picker router.EndpointPicker

	if len(view.Pods) > 0 {
		picker = s.Pickers.Resolve(view.Pods[0].RoutingLogic)
	}

	canReplay := x.replay != nil || out.Body == nil || out.Body == http.NoBody

	consumer := x.Consumer

	for n := 1; ; n++ {
		a := Attempt{Request: &x.RequestContext, Number: n, Target: state.PodTarget{URL: x.Config.Kong}}

		if picker != nil {
			target, err := picker.Pick(x.Signals, view)
			if err != nil {
				return err
			}

			a.Target = target
		}

		a.CanRetry = picker != nil && len(view.Pods) > 1 && a.Number == 1 && canReplay

		a.UpstreamProtocol = x.targetWire(nil, route)

		again, err := s.attempt(w, out, x, &a, path, suffix, route, canReplay)
		if !again || out.Context().Err() != nil {
			return err
		}

		x.resetResponse(consumer)
		x.Signals.ExcludeUID = a.Target.UID
	}
}

func (x *exchange) targetWire(provider []string, route state.Route) protocol.ID {
	if !x.managed {
		return x.Wire
	}

	if len(provider) == 0 {
		provider = route.ProtocolsFor(x.Model)
	}

	if len(provider) != 0 {
		if slices.Contains(provider, string(x.Wire)) {
			return x.Wire
		}
		// attemptRequest checks unsupported wire IDs before forwarding native requests.
		return protocol.ID(provider[0])
	}

	if x.Wire.Path() != "" {
		return protocol.OpenAIChat
	}

	return x.Wire
}

func (s *Server) prepare(w http.ResponseWriter, x *exchange, out *http.Request, media, boundary string, passthrough bool) error {
	fromFirstHop := x.Signals.HasPrefix || x.Signals.Session != ""

	if x.Signals.Session == "" {
		x.Signals.Session = out.Header.Get(s.Options.SessionKey)
		if x.Signals.Session == "" {
			x.Signals.Session = out.Header.Get("X-Session-ID")
		}
	}

	if passthrough || out.Method != http.MethodPost {
		return nil
	}

	front := s.Options.Mode == Front

	if media == "multipart/form-data" && x.managed {
		return s.prepareMultipart(w, x, out, boundary)
	}

	if !x.managed && (front || x.Wire == "") {
		return nil
	}

	if media != jsonMediaType {
		if front {
			return bad(errors.New("expected application/json"))
		}

		return nil
	}

	return s.prepareJSON(x, out, fromFirstHop)
}

func (s *Server) prepareJSON(x *exchange, out *http.Request, fromFirstHop bool) error {
	front := s.Options.Mode == Front
	// On trusted first-hop requests the router already has the key. Retain a bounded
	// replay body only for JSON inference, never for an opaque upload.
	raw, err := readBounded(out.Body, 16<<20)
	if err != nil {
		return err
	}

	x.replay = raw

	if !front && fromFirstHop {
		return nil
	}

	if front {
		x.requestBody = raw[:min(len(raw), traceLimit)]
	}

	env, err := protocol.Inspect(raw)
	if err != nil {
		if !front {
			return nil
		}

		return bad(err)
	}

	x.Envelope = env
	x.Model = env.Model
	x.Signals.HasPrefix = env.HasPrefix
	x.Signals.PrefixHash = env.PrefixHash

	if x.Signals.Session == "" {
		if v := env.Fields[s.Options.SessionKey]; v != nil {
			_ = json.Unmarshal(v, &x.Signals.Session)
		}
	}

	if x.Signals.Session == "" {
		x.Signals.Session = env.Session
	}

	if front && !ValidModel(x.Model) {
		return bad(errors.New("invalid model field"))
	}

	return nil
}

func readBounded(r io.Reader, n int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, n+1))
	if int64(len(b)) > n {
		return nil, &HTTPError{Status: 413, Code: "size_limit", Message: "JSON body exceeds limit"}
	}

	return b, err
}

func upstreamRequest(out *http.Request, ctx context.Context, base, path string, replay []byte) (*http.Request, error) {
	u, err := url.Parse(strings.TrimSuffix(base, "/") + path)
	if err != nil {
		return nil, err
	}

	req := out.Clone(ctx)
	u.RawQuery = out.URL.RawQuery
	req.URL = u
	req.Host = u.Host
	req.RequestURI = ""

	if replay != nil {
		req.Body = io.NopCloser(bytes.NewReader(replay))
		req.ContentLength = int64(len(replay))
		req.Header.Del("Content-Length")
	}

	return req, nil
}

func workingRequest(w http.ResponseWriter, r *http.Request, total time.Duration) (*http.Request, func()) {
	if total == 0 {
		return r.Clone(r.Context()), func() {}
	}

	ctx, cancel := context.WithTimeout(r.Context(), total)
	out := r.Clone(ctx)
	end, _ := ctx.Deadline()
	controller := http.NewResponseController(w)

	if out.Body != nil && out.Body != http.NoBody {
		_ = controller.SetReadDeadline(end)
	}
	// Work stops at end. Reserve a bounded write window for the final error;
	// once net/http has failed a Flush the connection cannot be recovered.
	_ = controller.SetWriteDeadline(end.Add(time.Second))

	return out, func() {
		cancel()

		_ = controller.SetReadDeadline(time.Time{})
		_ = controller.SetWriteDeadline(time.Time{})
	}
}
