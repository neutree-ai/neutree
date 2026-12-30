package proxy

import (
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
		RequestContext: RequestContext{
			IngressContext: IngressContext{Request: out, Config: s.Store.Config(), ID: uuid.NewString()},
		},
		started: time.Now(), downstream: r.Context(), traceLimit: s.Options.TraceBodyLimit,
	}
	w.Header().Set("X-Request-Id", x.ID)

	cleanHop(out.Header)
	cleanInternal(out.Header)

	path := r.URL.EscapedPath()
	rawSuffix, suffix, key, workspace, endpointType, endpointName, pathErr := requestRoute(path)
	x.Wire = protocol.Detect(suffix)
	x.RouteKey = key
	x.PathSuffix = suffix
	x.Workspace, x.EndpointType, x.EndpointName = workspace, endpointType, endpointName

	media, params, _ := mime.ParseMediaType(out.Header.Get("Content-Type"))

	if out.Method == http.MethodPost && key != "" {
		// Native media endpoints expose usage without a conversational codec.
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

	s.forward(w, out, &x, path, rawSuffix, key, media, params["boundary"])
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
	raw, err := protocol.MarshalNoEscape(fields)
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
	if x.traceLimit > 0 {
		x.requestBody = raw[:min(len(raw), x.traceLimit)]
	}

	x.Request.Header.Set(internal+"Model", x.Model)

	return nil
}

func requestRoute(path string) (rawSuffix, cleanSuffix, key, workspace, endpointType, endpointName string, err error) {
	if path == "" || path == "/" {
		return "/", "/", "", "", "", "", nil
	}

	trimmed := strings.TrimPrefix(path, "/")
	trailing := strings.HasSuffix(trimmed, "/")

	if trailing {
		trimmed = strings.TrimSuffix(trimmed, "/")
	}

	if trimmed == "" {
		return path, path, "", "", "", "", bad(errors.New("invalid request path"))
	}

	rawSegs := strings.Split(trimmed, "/")
	segs := make([]string, len(rawSegs))

	for i, raw := range rawSegs {
		if raw == "" {
			return path, path, "", "", "", "", bad(errors.New("invalid request path"))
		}

		decoded, unescapeErr := url.PathUnescape(raw)
		if unescapeErr != nil {
			return path, path, "", "", "", "", bad(unescapeErr)
		}

		if decoded == "." || decoded == ".." || strings.Contains(decoded, "/") || strings.ContainsRune(decoded, 0) {
			return path, path, "", "", "", "", bad(errors.New("invalid request path"))
		}

		segs[i] = decoded
	}

	cleanSuffix = "/" + strings.Join(segs, "/")
	if trailing {
		cleanSuffix += "/"
	}

	rawSuffix = path

	if len(segs) >= 5 && segs[0] == "workspace" && (segs[2] == "endpoint" || segs[2] == "external-endpoint") {
		workspace, endpointType, endpointName = segs[1], segs[2], segs[3]
		key = "/workspace/" + workspace + "/" + endpointType + "/" + endpointName
		rawPrefix := "/" + strings.Join(rawSegs[:4], "/")
		rawSuffix = strings.TrimPrefix(path, rawPrefix)
		cleanSuffix = "/" + strings.Join(segs[4:], "/")

		if trailing {
			cleanSuffix += "/"
		}
	}

	return rawSuffix, cleanSuffix, key, workspace, endpointType, endpointName, nil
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

func (x *exchange) targetWire(route state.Route) protocol.ID {
	if provider := route.ProtocolsFor(x.Model); len(provider) != 0 {
		if slices.Contains(provider, string(x.Wire)) {
			return x.Wire
		}
		// buildRequest checks unsupported wire IDs before forwarding native requests.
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
	raw, err := readBounded(out.Body, s.Options.MaxJSONRequestBytes, http.StatusRequestEntityTooLarge, "request JSON body exceeds limit")
	if err != nil {
		return err
	}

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

// The transport can retain the request throughout a streaming response.
// Drop the encoded bytes on the last read. Close may run concurrently.
type upstreamJSONBody []byte

func (body *upstreamJSONBody) Read(p []byte) (int, error) {
	if len(*body) == 0 {
		return 0, io.EOF
	}

	n := copy(p, *body)
	if n == len(*body) {
		*body = nil
	} else {
		*body = (*body)[n:]
	}

	return n, nil
}

func upstreamRequest(out *http.Request, ctx context.Context, base, path string, body []byte) (*http.Request, error) {
	u, err := url.Parse(strings.TrimSuffix(base, "/") + path)
	if err != nil {
		return nil, err
	}

	req := out.Clone(ctx)
	u.RawQuery = out.URL.RawQuery
	req.URL = u
	req.Host = u.Host
	req.RequestURI = ""

	if body != nil {
		reader := upstreamJSONBody(body)
		req.Body = io.NopCloser(&reader)
		req.ContentLength = int64(len(body))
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
