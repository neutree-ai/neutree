package calloutbuiltin

import (
	"errors"
	"strings"

	"golang.org/x/net/http/httpguts"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const pathHeaderModifier = "/v1/header-modifier"

type headerModifierParams struct {
	Headers []headerEntry `json:"headers"`
}

type headerEntry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func headerModifier(request callout.Request) (callout.Response, error) {
	if request.Stage != state.StageRequest {
		return callout.Response{}, errors.New("header_modifier requires request stage")
	}

	var params headerModifierParams

	if err := decodeParams(request.Params, &params); err != nil {
		return callout.Response{}, err
	}

	if len(params.Headers) < 1 || len(params.Headers) > 8 {
		return callout.Response{}, errors.New("header_modifier requires 1 to 8 headers")
	}

	values := make(map[string]string, len(params.Headers))
	seen := make(map[string]bool, len(params.Headers))

	for _, header := range params.Headers {
		if len(header.Name) > 128 || state.ValidatePolicyHeaderName(header.Name) != nil {
			return callout.Response{}, errors.New("invalid or forbidden header name")
		}

		if len(header.Value) > 8192 || !httpguts.ValidHeaderFieldValue(header.Value) {
			return callout.Response{}, errors.New("invalid header value")
		}

		key := strings.ToLower(header.Name)
		if seen[key] {
			return callout.Response{}, errors.New("duplicate header name")
		}

		seen[key] = true
		values[header.Name] = header.Value
	}

	return allowTags(map[string]string{"header_modifier_applied": trueValue}, map[string]any{"set_headers": values}), nil
}
