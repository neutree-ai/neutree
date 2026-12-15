package proxy

import (
	"context"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/router"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

// Timers cancel only this upstream attempt. The handler owns all downstream writes.
func deadline(d time.Duration, cancel context.CancelCauseFunc) func() {
	if d <= 0 {
		return func() {}
	}

	t := time.AfterFunc(d, func() { cancel(context.DeadlineExceeded) })

	return func() { t.Stop() }
}

type idleReader struct {
	io.Reader
	idle      time.Duration
	cancel    context.CancelCauseFunc
	stopFirst func()
}

func (r *idleReader) Read(p []byte) (int, error) {
	stop := deadline(r.idle, r.cancel)
	defer stop()

	n, err := r.Reader.Read(p)
	if n > 0 && r.stopFirst != nil {
		r.stopFirst()
		r.stopFirst = nil
	}

	return n, err
}

func (s *Server) attempt(w http.ResponseWriter, out *http.Request, x *exchange, a *Attempt, path, suffix string,
	route state.Route, canReplay bool,
) (again bool, err error) {
	if a.release != nil {
		defer a.release()
	}

	ctx, cancel := context.WithCancelCause(out.Context())
	defer cancel(nil)

	for _, h := range x.hooks {
		if hook, ok := h.(AttemptHook); ok {
			if err := hook.OnAttemptStart(a); err != nil {
				return false, err
			}

			defer func() { a.Err = err; hook.OnAttemptDone(a) }()
		}
	}

	a.CanRetry = a.CanRetry && canReplay

	req, err := s.attemptRequest(ctx, out, x, a, path, suffix, route)
	if err != nil {
		return false, err
	}

	acquired := deadline(s.Options.Connect, cancel)
	defer acquired()

	start := time.Now()
	if load := a.Target.Load; load != nil {
		load.Arrive(start)

		if err := load.Acquire(ctx); err != nil {
			return a.CanRetry, context.Cause(ctx)
		}

		defer func() { load.Release(); load.Finish(start, time.Now()) }()
	}
	var written atomic.Pointer[time.Time]
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn:      func(httptrace.GotConnInfo) { acquired() },
		WroteRequest: func(httptrace.WroteRequestInfo) { now := time.Now(); written.Store(&now) },
	}))

	resp, err := s.transport.RoundTrip(req)
	if err != nil {
		return a.transportFailure(ctx, err)
	}

	defer resp.Body.Close()

	if a.retryStatus(resp.StatusCode) {
		return true, errors.New(resp.Status)
	}

	if x.managed && a.provider == nil {
		x.Consumer = resp.Header.Get(internal + "Consumer-Id")
		x.Upstream = resp.Header.Get(internal + "Selected-Upstream")
		x.UpstreamModel = resp.Header.Get(internal + "Upstream-Model")
	}

	cleanHop(resp.Header)
	cleanInternal(resp.Header)

	wait := s.Options.First
	if t := written.Load(); wait > 0 && t != nil {
		wait = max(time.Nanosecond, wait-time.Since(*t))
	}

	first := deadline(wait, cancel)
	defer first()

	body := &idleReader{Reader: resp.Body, idle: s.Options.Idle, cancel: cancel, stopFirst: first}
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))

	stream := relaysSSE(s.Options.Mode, x, a.Target, resp.StatusCode, media)
	if stream {
		body.stopFirst = nil

		if len(x.streamHooks) > 0 {
			a.CanRetry = false
		}
	}

	err = s.relayResponse(w, x, a, resp, body, first, stream, media)

	if terminalError(err) {
		return false, err
	}

	if cause := context.Cause(ctx); cause != nil && (err != nil || !x.terminal) {
		err = cause
	}

	if err != nil && x.committed && !(stream && x.managed) && x.downstream.Err() == nil {
		x.Err = err
		// net/http must not produce a clean chunked EOF after a partial binary/JSON body.
		panic(http.ErrAbortHandler)
	}

	return !x.committed && a.retryRead(err), err
}

func (a *Attempt) transportFailure(ctx context.Context, err error) (bool, error) {
	coolOnDialFailure(a.Target.Load, err)

	var op *net.OpError

	if cause := context.Cause(ctx); cause != nil {
		err = cause
	} else if a.provider != nil && errors.As(err, &op) && op.Op == "dial" && !op.Timeout() {
		err = router.ErrNoBackend
	}

	return a.retryTransport(err), err
}

func (a *Attempt) retryStatus(status int) bool {
	switch status {
	case 429, 502, 503, 504:
		return a.CanRetry && (a.reserveRetry == nil || a.reserveRetry("http_"+strconv.Itoa(status)))
	default:
		return false
	}
}

func (a *Attempt) retryRead(err error) bool {
	if !a.CanRetry || err == nil {
		return false
	}

	if errors.Is(err, errFirstEvent) {
		return true
	}

	if a.provider != nil {
		return a.retryTransport(err)
	}
	var network net.Error

	return errors.Is(err, io.ErrUnexpectedEOF) || errors.As(err, &network)
}

func terminalError(err error) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Terminal
}

func (x *exchange) commit(w http.ResponseWriter, resp *http.Response, a *Attempt, stopFirst func()) error {
	if x.committed {
		return nil
	}

	if err := x.Request.Context().Err(); err != nil {
		return err
	}

	for _, h := range x.hooks {
		if hook, ok := h.(AttemptHook); ok {
			if err := hook.OnAttemptResponse(a, resp); err != nil {
				return err
			}
		}
	}

	stopFirst()

	for k, v := range resp.Header {
		w.Header()[k] = v
	}

	x.committed = true
	x.Status = resp.StatusCode
	w.Header().Set("X-Request-Id", x.ID)
	w.WriteHeader(x.Status)

	return nil
}

func (s *Server) relayResponse(w http.ResponseWriter, x *exchange, a *Attempt, resp *http.Response, body *idleReader,
	stopFirst func(), stream bool, media string,
) error {
	x.streaming = false
	jsonBody := media == jsonMediaType || strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json")
	textBody := x.Wire != "" || jsonBody || strings.HasPrefix(media, "text/")
	commit := func() error { return x.commit(w, resp, a, stopFirst) }
	deliver := func(data []byte, flush bool) error {
		if err := commit(); err != nil {
			return err
		}

		if x.managed {
			if textBody {
				x.captureResponse(data)
			} else if len(x.responseBody) == 0 {
				x.captureResponse([]byte("[binary response]"))
			}
		}

		if _, err := w.Write(data); err != nil {
			return err
		}

		if flush {
			return http.NewResponseController(w).Flush()
		}

		return nil
	}

	var reader io.Reader = body

	switch {
	case x.IsDirectModelList() && resp.StatusCode/100 == 2:
		b, err := x.filterModelList(resp, body)
		if err != nil {
			return err
		}

		return deliver(b, false)
	case stream:
		resp.Header.Del("Content-Length")

		frames := protocol.NewFrameReader(body)

		if x.managed {
			x.streaming = true

			if len(x.streamHooks) > 0 {
				a.CanRetry = false
			}

			releases, err := x.openStreamHooks()
			if err != nil {
				return err
			}

			if len(releases) > 0 {
				defer func() {
					for i := len(releases) - 1; i >= 0; i-- {
						releases[i]()
					}
				}()
			}

			return x.streamResponse(w, body, frames, stopFirst, a, deliver, s.Options.KeepAlive, s.Codecs[x.Wire])
		}

		if err := x.writeFirstFrame(frames, a, stopFirst, deliver); err != nil {
			return err
		}

		reader = frames.Reader
	case x.managed && (x.Wire != "" || jsonBody) && resp.StatusCode/100 != 2:
		b, err := readBounded(body, 16<<20)
		if err != nil {
			return err
		}

		resp.Header.Del("Content-Length")
		resp.Header.Set("Content-Type", jsonMediaType)

		return deliver(protocol.UpstreamErrorEnvelope(x.Wire, resp.StatusCode, b, x.clientCodec == nil), false)
	case x.managed && (x.Wire != "" || jsonBody) && resp.StatusCode == 200:
		return s.relayJSON(x, a, resp, body, deliver)
	}

	return copyBody(reader, commit, deliver)
}

func (s *Server) relayJSON(x *exchange, a *Attempt, resp *http.Response, body io.Reader, deliver func([]byte, bool) error) error {
	if len(x.responseHooks) > 0 {
		a.CanRetry = false
	}

	decode, encode := x.responseCodecs(len(x.responseHooks) > 0, s.Codecs[x.Wire])
	b, err := x.jsonResponse(body, decode, encode)

	if err == nil {
		if encode != nil {
			resp.Header.Del("Content-Length")
		}

		err = deliver(b, false)
	}

	return err
}

// openStreamHooks gives stream plugins one chance to acquire request-scoped resources.
func (x *exchange) openStreamHooks() ([]func(), error) {
	var releases []func()
	active := x.streamHooks[:0]

	for _, hook := range x.streamHooks {
		open, ok := hook.(StreamOpenHook)
		if !ok {
			active = append(active, hook)
			continue
		}

		isActive, release, err := open.OnStreamOpen()
		if err != nil {
			for i := len(releases) - 1; i >= 0; i-- {
				releases[i]()
			}

			return nil, err
		}

		if release != nil {
			releases = append(releases, release)
		}

		if isActive {
			active = append(active, hook)
		}
	}

	x.streamHooks = active

	return releases, nil
}

func copyBody(reader io.Reader, commit func() error, deliver func([]byte, bool) error) error {
	var err error
	var buf [32 << 10]byte

	for err == nil {
		var n int

		n, err = reader.Read(buf[:])
		if n > 0 {
			if e := deliver(buf[:n], true); e != nil {
				err = e
				break
			}
		}

		if err == io.EOF {
			err = commit()
			break
		}
	}

	return err
}

var errFirstEvent = errors.New("upstream returned an error as its first SSE event")

func coolOnDialFailure(load *state.BackendLoad, err error) {
	var op *net.OpError
	if load != nil && errors.As(err, &op) && op.Op == "dial" {
		load.CoolUntil.Store(time.Now().Add(5 * time.Second).UnixNano())
	}
}

func relaysSSE(mode string, x *exchange, target state.PodTarget, status int, media string) bool {
	return status == 200 && media == "text/event-stream" && (x.managed || mode == Cluster && x.Wire != "" && !target.Passthrough)
}

func (x *exchange) acceptFrame(f protocol.Frame, a *Attempt, stopFirst func()) (bool, error) {
	if x.committed {
		return true, nil
	}

	if !f.HasData {
		return false, nil
	}

	if a.CanRetry && f.Failed() && (a.reserveRetry == nil || a.reserveRetry(firstErrorCondition(f))) {
		return false, errFirstEvent
	}

	stopFirst()

	return true, nil
}

func (x *exchange) writeFirstFrame(frames *protocol.FrameReader, a *Attempt, stopFirst func(), deliver func([]byte, bool) error) error {
	for {
		frame, err := frames.Next()
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}

		if err != nil {
			return err
		}

		ok, err := x.acceptFrame(frame, a, stopFirst)
		if err != nil {
			return err
		}

		if ok {
			return deliver(frame.Raw, true)
		}
	}
}
