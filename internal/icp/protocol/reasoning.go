package protocol

import (
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
)

const (
	effortKey              = "reasoning_effort"
	outputConfig           = "output_config"
	adaptive               = "adaptive"
	disabled               = "disabled"
	enabled                = "enabled"
	minimumReasoningBudget = 1024
	reasoningBudgetSlack   = 4096
)

var reasoningBudgetLadder = [...]struct {
	effort string
	budget int
}{
	{effort: "minimal", budget: 1024},
	{effort: "low", budget: 2048},
	{effort: "medium", budget: 8192},
	{effort: "high", budget: 16384},
	{effort: "xhigh", budget: 32000},
}

type Reasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
	// source names the Messages field the value comes from. It is empty for other clients.
	source string
}

var effortLevels = []string{optionNone, "minimal", "low", "medium", "high", "xhigh", "max"}

func effortValue(raw json.RawMessage, path string) (string, error) {
	return enumOption(raw, path, effortLevels...)
}

func anthropicManualDefault(raw json.RawMessage) (bool, error) {
	if isNull(raw) {
		return false, nil
	}

	var thinking struct {
		Type string `json:"type"`
	}

	if err := json.Unmarshal(raw, &thinking); err != nil {
		return false, err
	}

	return thinking.Type == enabled, nil
}

func (req *Request) readOutputOptions(wire ID, fields map[string]json.RawMessage) error {
	var err error

	switch wire {
	case OpenAIChat:
		if req.Reasoning.Effort, err = hintOption(fields[effortKey], effortKey, req.Dropped, effortLevels...); err != nil {
			return err
		}

		return req.OutputFormat.decode(wire, responseFormat, fields[responseFormat], req.Dropped)
	case OpenAIResponses:
		options, err := hintObject(fields[blockText], blockText, req.Dropped, "format")
		if err != nil {
			return err
		}

		reasoning, err := hintObject(fields[itemReason], itemReason, req.Dropped, "effort", "summary")
		if err != nil {
			return err
		}

		if req.Reasoning.Effort, err = hintOption(reasoning["effort"], "reasoning.effort", req.Dropped, effortLevels...); err != nil {
			return err
		}

		if req.Reasoning.Summary, err = hintOption(reasoning["summary"], "reasoning.summary", req.Dropped, optionAuto, "concise", "detailed"); err != nil {
			return err
		}

		return req.OutputFormat.decode(wire, "text.format", options["format"], req.Dropped)
	case AnthropicMessages:
		options, err := hintObject(fields[outputConfig], outputConfig, req.Dropped, "effort", "format")
		if err != nil {
			return err
		}

		if req.Reasoning, err = readAnthropicReasoning(fields, options["effort"], req.Dropped); err != nil {
			return err
		}

		return req.OutputFormat.decode(wire, "output_config.format", options["format"], req.Dropped)
	}

	return nil
}

func readAnthropicReasoning(fields map[string]json.RawMessage, effort json.RawMessage, dropped *Dropped) (Reasoning, error) {
	var r Reasoning
	var err error

	r.Effort, err = hintOption(effort, "output_config.effort", dropped, "low", "medium", "high", "xhigh", "max")
	if r.Effort != "" {
		r.source = "output_config.effort"
	}

	if err != nil || isNull(fields[blockThink]) {
		return r, err
	}

	t, err := hintObject(fields[blockThink], blockThink, dropped, "type", "budget_tokens", "display")
	if err != nil {
		return r, err
	}

	display, err := hintOption(t["display"], "thinking.display", dropped, "summarized", "omitted")
	if err != nil {
		return r, err
	}

	if display == "summarized" {
		r.Summary = optionAuto
		r.source = cmp.Or(r.source, "thinking.display")
	}

	mode, err := hintOption(t["type"], "thinking.type", dropped, enabled, disabled, adaptive)
	if err != nil {
		return r, err
	}

	if mode != enabled && !isNull(t["budget_tokens"]) {
		dropped.add("thinking.budget_tokens")
	}

	switch mode {
	case disabled:
		if r.Effort != "" {
			dropped.add("output_config.effort")
		}

		r.Effort = optionNone
	case adaptive:
		if r.Effort == "" {
			r.Effort, r.source = "high", "thinking.type"
		}
	case enabled:
		if isNull(t["budget_tokens"]) {
			break
		}

		var budget int
		if err := json.Unmarshal(t["budget_tokens"], &budget); err != nil {
			return r, errors.New("thinking.budget_tokens must be an integer")
		}

		if r.Effort == "" {
			r.Effort, r.source = effortForReasoningBudget(budget), "thinking.budget_tokens"
		}
	}

	return r, nil
}

func isReasoningDefault(key string) bool {
	return key == effortKey || key == itemReason || key == blockThink || key == outputConfig
}

// Client reasoning overrides the model's reasoning group as a unit. A model
// can specify target-native defaults or use reasoning_effort across protocols.
func applyOpenAIReasoning(wire ID, fields, defaults map[string]json.RawMessage, skipDefault bool) error {
	key := effortKey
	if wire == OpenAIResponses {
		key = itemReason
	}

	if isNull(fields[key]) && !skipDefault {
		switch {
		case !isNull(defaults[key]):
			fields[key] = defaults[key]
		case wire == OpenAIResponses:
			if !isNull(defaults[effortKey]) {
				var err error

				effort, err := effortValue(defaults[effortKey], effortKey)
				if err != nil {
					return err
				}

				fields[key], _ = json.Marshal(Reasoning{Effort: effort})
			}
		}
	}

	return nil
}

func applyAnthropicReasoning(fields, defaults map[string]json.RawMessage, skipDefaultFormat bool) error {
	if isNull(defaults[blockThink]) && isNull(defaults[effortKey]) && isNull(defaults[outputConfig]) {
		return nil
	}

	output := make(map[string]json.RawMessage)
	if raw := fields[outputConfig]; !isNull(raw) {
		if err := json.Unmarshal(raw, &output); err != nil {
			return err
		}
	}

	clientReasoning := !isNull(fields[blockThink]) || !isNull(output["effort"])

	before := maps.Clone(output)

	if err := mergeOutputDefaults(output, defaults[outputConfig], skipDefaultFormat, clientReasoning); err != nil {
		return err
	}

	if !rawMapsEqual(before, output) {
		fields[outputConfig], _ = json.Marshal(output)
	}

	if clientReasoning {
		return nil
	}

	var thinking map[string]json.RawMessage

	target := defaults[blockThink]
	if !isNull(target) {
		if err := json.Unmarshal(target, &thinking); err != nil {
			return err
		}
	}

	var style string
	if raw := thinking["type"]; !isNull(raw) {
		if err := json.Unmarshal(raw, &style); err != nil {
			return err
		}
	}

	manual := style == enabled

	switch {
	case manual && !isNull(thinking["budget_tokens"]):
		return applyNativeBudget(fields, thinking)
	case !manual && !isNull(target):
		fields[blockThink] = target
		return nil
	case !manual && (!isNull(output["effort"]) || isNull(defaults[effortKey])):
		return nil
	}

	// A type-only manual default uses the same budget table as a conversion.
	effort := defaults[effortKey]
	if !isNull(output["effort"]) {
		effort = output["effort"]
	}

	decodedEffort, err := effortValue(effort, effortKey)
	if err != nil {
		return err
	}

	return (Reasoning{Effort: decodedEffort}).writeAnthropic(fields, manual, output)
}

func applyNativeBudget(fields, thinking map[string]json.RawMessage) error {
	budget, err := parseReasoningBudget(thinking["budget_tokens"])
	if err != nil {
		return err
	}

	b, err := manualBudget(fields, budget)
	if err != nil {
		return err
	}

	if b == nil {
		return nil
	}

	thinking["budget_tokens"] = b
	fields[blockThink], _ = json.Marshal(thinking)

	return nil
}

// manualBudget returns nil when max_tokens leaves no room for the smallest thinking budget.
func manualBudget(fields map[string]json.RawMessage, budget int) (json.RawMessage, error) {
	if raw := fields[maxTokens]; !isNull(raw) {
		var limit int
		if err := json.Unmarshal(raw, &limit); err != nil {
			return nil, err
		}

		if limit <= minimumReasoningBudget {
			return nil, nil
		}

		budget = min(budget, max(minimumReasoningBudget, limit-minimumReasoningBudget))
	} else {
		fields[maxTokens] = json.RawMessage(strconv.Itoa(budget + reasoningBudgetSlack))
	}

	return json.RawMessage(strconv.Itoa(budget)), nil
}

func (r Reasoning) writeAnthropic(fields map[string]json.RawMessage, manual bool, output map[string]json.RawMessage) error {
	thinking := wireObject{"type": adaptive}

	switch {
	case r.Effort == optionNone:
		thinking["type"] = disabled
	case manual:
		budget := reasoningBudgetForEffort(r.Effort)
		if budget == 0 {
			// A summary-only request uses the default high effort.
			budget = reasoningBudgetForEffort("high")
		}

		b, err := manualBudget(fields, budget)
		if err != nil {
			return err
		}

		if b == nil {
			return nil
		}

		thinking["type"], thinking["budget_tokens"] = enabled, b
	case r.Effort != "":
		effort := r.Effort
		if effort == "minimal" {
			effort = "low"
		}

		output["effort"], _ = json.Marshal(effort)
		fields[outputConfig], _ = json.Marshal(output)
	}

	if r.Summary != "" && r.Effort != optionNone {
		thinking["display"] = "summarized"
	}

	fields[blockThink], _ = json.Marshal(thinking)

	return nil
}

func parseReasoningBudget(raw json.RawMessage) (int, error) {
	var budget int
	if err := json.Unmarshal(raw, &budget); err != nil || budget < minimumReasoningBudget {
		return 0, errors.New("thinking.budget_tokens must be an integer >= 1024")
	}

	return budget, nil
}

func reasoningBudgetForEffort(effort string) int {
	for _, level := range reasoningBudgetLadder {
		if level.effort == effort {
			return level.budget
		}
	}

	if effort == "max" {
		return reasoningBudgetLadder[len(reasoningBudgetLadder)-1].budget
	}

	return 0
}

func effortForReasoningBudget(budget int) string {
	for _, level := range reasoningBudgetLadder {
		if budget <= level.budget {
			return level.effort
		}
	}

	return "max"
}
