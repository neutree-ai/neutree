package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

func (s *Server) buildRequest(ctx context.Context, out *http.Request, x *exchange, path, suffix string, route state.Route) (*http.Request, error) {
	if !x.managed {
		return upstreamRequest(out, ctx, x.Config.Kong, path, nil)
	}

	wire := x.targetWire(route)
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
		// Multipart is a one-shot body, not a JSON envelope.
		return upstreamRequest(out, ctx, x.Config.Kong, path, nil)
	}

	if x.Wire.Path() == "" {
		wire = x.Wire
	}

	if wire == protocol.OpenAIChat && x.Wire == wire {
		if (!x.Envelope.Stream && len(x.responseHooks) > 0) || (x.Envelope.Stream && len(x.streamHooks) > 0) {
			if err := protocol.ValidateOpenAIChatN(x.Envelope, route.ModelDefaults[x.Model]); err != nil {
				return nil, bad(err)
			}
		}

		if x.PromptInspected {
			if err := protocol.ValidateChatReferences(x.Envelope); err != nil {
				return nil, bad(err)
			}
		}
	}

	body, err := s.encodeRequest(x, wire, route)
	if err != nil {
		return nil, err
	}

	if suffixPath := wire.Path(); suffixPath != "" {
		path = strings.TrimSuffix(path, suffix) + suffixPath
	}

	req, err := upstreamRequest(out, ctx, x.Config.Kong, path, body)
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

func (s *Server) encodeRequest(x *exchange, wire protocol.ID, route state.Route) ([]byte, error) {
	defaults := route.ModelDefaults[x.Model]
	if wire.Path() == "" {
		defaults = nil
	}

	if wire == x.Wire {
		body, err := protocol.RewriteSame(wire, x.Envelope, defaults)
		if err != nil {
			return nil, bad(err)
		}

		return body, nil
	}

	x.clientCodec, x.upstreamCodec = s.Codecs[x.Wire], s.Codecs[wire]
	if x.clientCodec == nil || x.upstreamCodec == nil {
		return nil, conversionUnavailable()
	}

	ir, err := x.clientCodec.DecodeRequest(x.Envelope)
	if err != nil {
		return nil, bad(err)
	}

	x.toolRefs = ir.ToolRefs()

	body, err := x.upstreamCodec.EncodeRequest(ir, protocol.EncodeOpts{Model: x.Model, Defaults: defaults, IncludeUsage: x.Envelope.Stream})
	if err != nil {
		return nil, bad(err)
	}

	if ir.Dropped != nil && len(*ir.Dropped) > 0 {
		// Agents send the same fields with every request.
		slog.Debug("request features dropped in protocol conversion", "request_id", x.ID, "from", x.Wire, "to", wire, "features", *ir.Dropped)
	}

	return body, nil
}
