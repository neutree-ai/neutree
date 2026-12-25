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
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type Server struct {
	Options        Options
	Store          *state.Store
	Codecs         map[protocol.ID]protocol.Codec
	Observers      map[protocol.ID]protocol.Observer
	Sink           UsageSink
	Plugins        []Plugin
	MetricsWriters []func(io.Writer)
	Draining       atomic.Bool
	spillSlots     chan struct{}
	transport      *http.Transport
}

func NewServer(o Options, s *state.Store) *Server {
	if o.MultipartPrefixLimit <= 0 {
		o.MultipartPrefixLimit = 64 << 20
	}

	if o.MultipartSpillThreshold <= 0 {
		o.MultipartSpillThreshold = sniffBytes
	}

	if o.MultipartSpillSlots <= 0 {
		o.MultipartSpillSlots = 16
	}

	if o.MultipartModelTimeout <= 0 {
		o.MultipartModelTimeout = 60 * time.Second
	}

	dialer := net.Dialer{Timeout: o.Dial, KeepAlive: 30 * time.Second}

	return &Server{
		Options: o, Store: s, spillSlots: make(chan struct{}, o.MultipartSpillSlots),
		Observers: protocol.Observers(), Codecs: protocol.Codecs(),
		transport: &http.Transport{
			DialContext: dialer.DialContext, DisableCompression: true,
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

	if !errors.As(err, &typed) && !errors.Is(err, context.DeadlineExceeded) && !os.IsTimeout(err) && errors.Is(x.downstream.Err(), context.Canceled) {
		x.Status = 499
		return
	}

	f := &HTTPError{Status: 502, Code: "upstream_error", Message: "upstream request failed"}

	switch {
	case errors.As(err, &typed):
		f = typed
	case errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err):
		f = &HTTPError{Status: 504, Code: "upstream_timeout", Message: "upstream timed out"}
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
		if s.Draining.Load() || s.Store.Config() == nil {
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
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		s.metrics(w)

		return
	}

	if s.Store.Config() == nil {
		http.Error(w, "not ready", 503)
		return
	}

	out, done := workingRequest(w, r, s.Options.Total)
	defer done()

	x := exchange{
		CompleteContext: CompleteContext{
			RequestContext: RequestContext{
				IngressContext: IngressContext{Request: out, Config: s.Store.Config(), ID: uuid.NewString()},
			},
		},
		started: time.Now(), downstream: r.Context(), traceLimit: s.Options.TraceBodyLimit,
	}
	w.Header().Set("X-Request-Id", x.ID)

	cleanHop(out.Header)
	cleanInternal(out.Header)

	path := r.URL.EscapedPath()
	suffix, key, pathErr := requestRoute(path)
	x.Wire = protocol.Detect(suffix)
	x.RouteKey = key
	x.PathSuffix = suffix

	if parts := strings.Split(key, "/"); len(parts) >= 5 {
		x.Workspace, x.EndpointType, x.EndpointName = parts[2], parts[3], parts[4]
	}

	media, params, _ := mime.ParseMediaType(out.Header.Get("Content-Type"))

	if out.Method == http.MethodPost && key != "" {
		// Multipart and native media endpoints expose usage without a conversational codec.
		nativeMedia := strings.HasPrefix(suffix, "/v1/images/") || strings.HasPrefix(suffix, "/v1/audio/")
		x.managed = x.Wire != "" || (media == "multipart/form-data" || media == jsonMediaType) && nativeMedia
	}

	defer x.complete(s.Sink)

	if err := x.initHooks(s.Plugins); err != nil {
		x.fail(w, err)
		return
	}

	if pathErr != nil {
		x.fail(w, pathErr)
		return
	}
	var err error

	out.URL.RawQuery, err = scrubQuery(out.URL.RawQuery)
	if err != nil {
		x.fail(w, bad(err))
		return
	}

	for _, h := range x.hooks {
		if hook, ok := h.(IngressHook); ok {
			if err := hook.OnIngress(&x.IngressContext); err != nil {
				x.fail(w, err)
				return
			}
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
	x.replay, x.requestIR, x.encodedBody, x.encodedWire = raw, nil, nil, ""
	x.Request.Header.Set(internal+"Model", x.Model)

	return nil
}

func requestRoute(path string) (suffix, key string, err error) {
	suffix = path
	p := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 5)

	if len(p) == 5 && p[0] == "workspace" && (p[2] == "endpoint" || p[2] == "external-endpoint") {
		suffix = "/" + p[4]
		p[1], err = url.PathUnescape(p[1])

		if err == nil {
			p[3], err = url.PathUnescape(p[3])
		}

		key = "/" + strings.Join(p[:4], "/")
	}

	if err != nil {
		return suffix, "", bad(err)
	}

	return suffix, key, nil
}

func (s *Server) forward(w http.ResponseWriter, out *http.Request, x *exchange, path, suffix, routeKey, media, boundary string) {
	if err := s.prepare(w, x, out, media, boundary); err != nil {
		x.fail(w, err)
		return
	}

	if out.Body != nil {
		defer out.Body.Close()
	}

	if err := x.runRequestHooks(); err != nil {
		x.fail(w, err)
		return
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

		out.Header.Set("Accept-Encoding", "identity")
	}

	if err := s.dispatch(w, out, x, path, suffix, x.Config.Routes[routeKey]); err != nil {
		x.fail(w, err)
	}
}

func (x *exchange) runRequestHooks() error {
	x.rewrite = x.RewriteRequest

	defer func() { x.rewrite = nil }()

	for _, h := range x.hooks {
		hook, ok := h.(RequestHook)
		if !ok {
			continue
		}

		if err := hook.OnRequest(&x.RequestContext); err != nil {
			return err
		}
	}

	return nil
}

func (s *Server) dispatch(w http.ResponseWriter, out *http.Request, x *exchange, path, suffix string, route state.Route) error {
	canReplay := x.replay != nil || out.Body == nil || out.Body == http.NoBody
	consumer := x.Consumer

	for n := 1; ; n++ {
		a := Attempt{Request: &x.RequestContext, Number: n, Target: AttemptTarget{URL: x.Config.Kong}}
		a.UpstreamProtocol = x.targetWire(nil, route)
		again, err := s.attempt(w, out, x, &a, path, suffix, route, canReplay)

		if !again || out.Context().Err() != nil {
			return err
		}

		x.resetResponse(consumer)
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

func (s *Server) prepare(w http.ResponseWriter, x *exchange, out *http.Request, media, boundary string) error {
	if out.Method != http.MethodPost {
		return nil
	}

	if media == "multipart/form-data" && x.Wire == "" && x.managed {
		return s.prepareMultipart(w, x, out, boundary)
	}

	if !x.managed {
		return nil
	}

	if media != jsonMediaType {
		return bad(errors.New("expected application/json"))
	}

	return s.prepareJSON(x, out)
}

func (s *Server) prepareJSON(x *exchange, out *http.Request) error {
	// Retain a bounded replay body only for JSON inference, never for an opaque upload.
	raw, err := readBounded(out.Body, s.Options.MaxJSONRequestBytes, http.StatusRequestEntityTooLarge, "request JSON body exceeds limit")
	if err != nil {
		return err
	}

	x.replay = raw

	if x.traceLimit > 0 {
		x.requestBody = raw[:min(len(raw), x.traceLimit)]
	}

	env, err := protocol.Inspect(raw)
	if err != nil {
		return bad(err)
	}

	x.Envelope = env
	x.Model = env.Model

	if !ValidModel(x.Model) {
		return bad(errors.New("invalid model field"))
	}

	return nil
}

func readBounded(r io.Reader, n int64, status int, msg string) ([]byte, error) {
	if n <= 0 {
		return io.ReadAll(r)
	}

	b, err := io.ReadAll(io.LimitReader(r, n+1))
	if int64(len(b)) > n {
		return nil, &HTTPError{Status: status, Code: "size_limit", Message: msg}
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
