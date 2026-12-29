package calloutbuiltin

import (
	"errors"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const pathSystemPrompt = "/v1/system-prompt"

type systemPromptParams struct {
	Prefix string `json:"prefix"`
}

func systemPrompt(request callout.Request) (callout.Response, error) {
	if request.Stage != state.StageRequest {
		return callout.Response{}, errors.New("system_prompt requires request stage")
	}

	var params systemPromptParams

	if err := decodeParams(request.Params, &params); err != nil {
		return callout.Response{}, err
	}

	if !validText(params.Prefix, 4096) {
		return callout.Response{}, errors.New("prefix must be nonblank UTF-8 text")
	}

	return allowTags(map[string]string{"system_prompt_applied": trueValue}, map[string]any{"system_prompt_prefix": params.Prefix}), nil
}
