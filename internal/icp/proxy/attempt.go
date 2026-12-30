package proxy

import (
	"context"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"strings"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

// Timers cancel only the upstream request. The handler owns all downstream writes.
func deadline(d time.Duration, cancel context.CancelCauseFunc) func() {
	if d <= 0 {
		return func() {}
	}

	t := time.AfterFunc(d, func() { cancel(context.DeadlineExceeded) })

	return func() { t.Stop() }
}

func providerRequestID(h http.Header, gatewayID string) string {
	if v := strings.TrimSpace(h.Get("X-Request-Id")); v != "" && v != gatewayID {
		return v
	}

	if v := strings.TrimSpace(h.Get("Request-Id")); v != "" && v != gatewayID {
		return v
	}

	return strings.TrimSpace(h.Get("X-Request-Id"))
}

func (s *Server) dispatch(w http.ResponseWriter, out *http.Request, x *exchange, path, suffix string, route state.Route) error {
	ctx, cancel := context.WithCancelCause(out.Context())
	defer cancel(nil)

	req, err := s.buildRequest(ctx, out, x, path, suffix, route)
	if err != nil {
		return err
	}

	acquired := deadline(s.Options.Connect, cancel)
	defer acquired()

	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { acquired() },
	}))

	resp, err := s.transport.RoundTrip(req)
	if err != nil {
		x.connectErr = true

		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}

		return err
	}

	defer resp.Body.Close()

	if x.managed {
		x.Consumer = resp.Header.Get(internal + "Consumer-Id")
		x.Upstream = resp.Header.Get(internal + "Selected-Upstream")
		x.UpstreamModel = resp.Header.Get(internal + "Upstream-Model")
		x.Unmetered = resp.Header.Get(internal+"Unmetered") == "1"
		x.ProviderRequestID = providerRequestID(resp.Header, x.ID)
	}

	cleanHop(resp.Header)
	cleanInternal(resp.Header)

	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))

	stream := relaysSSE(x, resp.StatusCode, media)

	err = s.relayResponse(w, x, resp, cancel, stream, media)

	if cause := context.Cause(ctx); cause != nil && (err != nil || !x.terminal) {
		err = cause
	}

	if err != nil && x.committed && !stream && x.downstream.Err() == nil {
		// net/http must not produce a clean chunked EOF after a partial binary/JSON body.
		panic(http.ErrAbortHandler)
	}

	return err
}

func (x *exchange) commit(w http.ResponseWriter, resp *http.Response) error {
	if x.committed {
		return nil
	}

	if err := x.Request.Context().Err(); err != nil {
		return err
	}

	for k, v := range resp.Header {
		w.Header()[k] = v
	}

	x.committed = true
	x.Status = resp.StatusCode
	w.Header().Set("X-Request-Id", x.ID)
	w.WriteHeader(x.Status)

	return nil
}

func (s *Server) relayResponse(w http.ResponseWriter, x *exchange, resp *http.Response,
	cancel context.CancelCauseFunc, stream bool, media string,
) error {
	jsonBody := media == jsonMediaType || strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json")
	textBody := x.Wire != "" || jsonBody || strings.HasPrefix(media, "text/")
	commit := func() error { return x.commit(w, resp) }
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
			if x.downstreamErr == nil {
				x.downstreamErr = err
			}

			return err
		}

		if flush {
			if err := http.NewResponseController(w).Flush(); err != nil {
				if x.downstreamErr == nil {
					x.downstreamErr = err
				}

				return err
			}
		}

		return nil
	}

	switch {
	case stream:
		resp.Header.Del("Content-Length")

		frames := protocol.NewFrameReader(resp.Body)
		x.streaming = true

		releases, err := x.openStreamHooks()
		if err != nil {
			x.hookErr = err
			return err
		}

		if len(releases) > 0 {
			defer func() {
				for i := len(releases) - 1; i >= 0; i-- {
					releases[i]()
				}
			}()
		}

		return x.streamResponse(w, frames, cancel, deliver, s.Options.KeepAlive, s.Codecs[x.Wire])
	case x.managed && (x.Wire != "" || jsonBody) && resp.StatusCode/100 != 2:
		b, err := readBounded(resp.Body, s.Options.MaxJSONResponseBytes, http.StatusBadGateway, "upstream response body exceeds limit")
		if err != nil {
			return err
		}

		resp.Header.Del("Content-Length")
		resp.Header.Set("Content-Type", jsonMediaType)

		return deliver(protocol.UpstreamErrorEnvelope(x.Wire, resp.StatusCode, b, x.clientCodec == nil), false)
	case x.managed && (x.Wire != "" || jsonBody) && resp.StatusCode == 200:
		decode, encode := x.responseCodecs(len(x.responseHooks) > 0, s.Codecs[x.Wire])
		b, rewritten, err := x.jsonResponse(resp.Body, s.Options.MaxJSONResponseBytes, decode, encode)

		if err == nil {
			if rewritten {
				resp.Header.Del("Content-Length")
			}

			err = deliver(b, false)
		}

		return err
	}

	return copyBody(resp.Body, commit, deliver)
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

		isActive, release, err := open.OnStreamOpen(&x.RequestContext)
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

func relaysSSE(x *exchange, status int, media string) bool {
	return status == 200 && media == "text/event-stream" && x.managed
}
