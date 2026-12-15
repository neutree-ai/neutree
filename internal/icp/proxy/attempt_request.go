package proxy

import (
	"context"
	"net/http"
	"strings"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

// Select the wire after attempt hooks have chosen the upstream. Cluster and
// opaque requests retain their original body and path.
func (s *Server) attemptRequest(ctx context.Context, out *http.Request, x *exchange, a *Attempt, path, suffix string, route state.Route) (*http.Request, error) {
	if !x.managed {
		return a.upstreamRequest(ctx, out, path, x.replay)
	}

	wire := a.UpstreamProtocol
	if wire.Path() == "" && wire != x.Wire {
		switch wire {
		case protocol.OpenAIEmbeddings, protocol.OpenAICompletions, protocol.OpenAIRerank:
			if x.Wire.Path() != "" {
				return nil, conversionUnavailable()
			}
		default:
			return nil, conversionUnavailable()
		}
	}

	if x.Envelope.Fields == nil {
		if a.model != "" && a.model != x.Model {
			return nil, bad(errMultipartMapping)
		}
		// Multipart is a one-shot body, not a JSON envelope.
		return a.upstreamRequest(ctx, out, path, x.replay)
	}

	if x.Wire.Path() == "" {
		wire = x.Wire
	}

	a.UpstreamProtocol = wire

	model := a.model
	if model == "" {
		model = x.Model
	}

	body, err := s.encodeAttempt(x, wire, route, model)
	if err != nil {
		return nil, err
	}

	if suffixPath := wire.Path(); suffixPath != "" {
		path = strings.TrimSuffix(path, suffix) + suffixPath
	}

	req, err := a.upstreamRequest(ctx, out, path, body)
	if err != nil {
		return nil, err
	}

	switch {
	case wire == protocol.AnthropicMessages:
		if wire != x.Wire {
			req.Header.Del("Anthropic-Beta")
		}

		if wire != x.Wire || req.Header.Get("Anthropic-Version") == "" {
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
	case wire.Path() != "":
		req.Header.Del("Anthropic-Version")
		req.Header.Del("Anthropic-Beta")
	}

	return req, nil
}

func conversionUnavailable() error {
	return &HTTPError{Status: http.StatusNotImplemented, Code: "protocol_conversion_unavailable", Message: "protocol conversion unavailable"}
}

func (s *Server) encodeAttempt(x *exchange, wire protocol.ID, route state.Route, model string) ([]byte, error) {
	if wire != x.Wire {
		x.clientCodec, x.upstreamCodec = s.Codecs[x.Wire], s.Codecs[wire]
		if x.clientCodec == nil || x.upstreamCodec == nil {
			return nil, conversionUnavailable()
		}
	}

	if x.encodedBody != nil && x.encodedWire == wire && x.encodedModel == model {
		return x.encodedBody, nil
	}

	defaults := route.ModelDefaults[x.Model]
	var body []byte

	var err error
	if wire == x.Wire {
		body, err = protocol.RewriteModel(wire, x.Envelope, defaults, model)
	} else {
		if x.requestIR == nil {
			ir, err := x.clientCodec.DecodeRequest(x.Envelope)
			if err != nil {
				return nil, bad(err)
			}

			x.requestIR = &ir
		}

		body, err = x.upstreamCodec.EncodeRequest(*x.requestIR, protocol.EncodeOpts{Model: model, Defaults: defaults, IncludeUsage: x.Envelope.Stream})
	}

	if err != nil {
		return nil, bad(err)
	}

	x.encodedWire, x.encodedModel, x.encodedBody = wire, model, body

	return body, nil
}
