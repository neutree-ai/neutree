package protocol

import "encoding/json"

type tokenDetails struct {
	Cached    *int64 `json:"cached_tokens"`
	Written   *int64 `json:"cache_write_tokens"`
	Creation  *int64 `json:"cache_creation_tokens"`
	Reasoning *int64 `json:"reasoning_tokens"`
}

func count(n *int64) int64 {
	if n == nil {
		return 0
	}

	return max(0, *n)
}

func nonNeg(n *int64) *int64 {
	if n == nil {
		return nil
	}

	v := max(0, *n)

	return &v
}

// A nil subset means the provider didn't report it. An explicit zero is significant.
func subset(n *int64, total int64) *int64 {
	if n == nil {
		return nil
	}

	v := min(count(n), total)

	return &v
}

func decodeAnthropicUsage(prior *Usage, input, output, cacheRead, cacheWrite *int64, cost *float64) Usage {
	u := Usage{Cost: cost}
	if prior != nil {
		u = *prior
		if cost != nil {
			u.Cost = cost
		}
	}

	uncached := count(u.Prompt) - count(u.CacheRead) - count(u.CacheWrite)
	if input != nil {
		uncached = count(input)
	}

	if output != nil {
		u.Completion = nonNeg(output)
	}

	if cacheRead != nil {
		u.CacheRead = cacheRead
	}

	if cacheWrite != nil {
		u.CacheWrite = cacheWrite
	}

	if input != nil || cacheRead != nil || cacheWrite != nil || u.Prompt != nil {
		prompt := uncached + count(u.CacheRead) + count(u.CacheWrite)
		u.Prompt = &prompt
	}

	u.Total = count(u.Prompt) + count(u.Completion)

	return u
}

// Anthropic updates individual cumulative counters in message_delta. Retain each
// missing counter, including the uncached input from the initial message_start.
func decodeUsage(wire ID, raw json.RawMessage, prior *Usage) (*Usage, error) {
	if isNull(raw) {
		return prior, nil
	}

	var v struct {
		Input             *int64       `json:"input_tokens"`
		Output            *int64       `json:"output_tokens"`
		Prompt            *int64       `json:"prompt_tokens"`
		Completion        *int64       `json:"completion_tokens"`
		Total             *int64       `json:"total_tokens"`
		CacheRead         *int64       `json:"cache_read_input_tokens"`
		CacheWrite        *int64       `json:"cache_creation_input_tokens"`
		InputDetails      tokenDetails `json:"input_tokens_details"`
		OutputDetails     tokenDetails `json:"output_tokens_details"`
		PromptDetails     tokenDetails `json:"prompt_tokens_details"`
		CompletionDetails tokenDetails `json:"completion_tokens_details"`
		FlatRead          *int64       `json:"cache_read_tokens"`
		FlatWrite         *int64       `json:"cache_creation_tokens"`
		FlatReasoning     *int64       `json:"reasoning_tokens"`
		Cost              *float64     `json:"cost"`
	}

	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}

	if v.Input == nil && v.Output == nil && v.Prompt == nil && v.Completion == nil && v.Total == nil &&
		v.CacheRead == nil && v.CacheWrite == nil && v.FlatRead == nil && v.FlatWrite == nil &&
		v.FlatReasoning == nil && v.Cost == nil &&
		v.InputDetails == (tokenDetails{}) && v.OutputDetails == (tokenDetails{}) &&
		v.PromptDetails == (tokenDetails{}) && v.CompletionDetails == (tokenDetails{}) {
		return prior, nil
	}

	var u Usage

	switch wire {
	case AnthropicMessages:
		u = decodeAnthropicUsage(prior, v.Input, v.Output, v.CacheRead, v.CacheWrite, v.Cost)
	default:
		u = Usage{Cost: v.Cost}
		input, output, details, outDetails := v.Input, v.Output, v.InputDetails, v.OutputDetails
		if wire == OpenAIChat && (v.Prompt != nil || v.Completion != nil) {
			input, output, details, outDetails = v.Prompt, v.Completion, v.PromptDetails, v.CompletionDetails
		}

		u.Prompt, u.Completion = nonNeg(input), nonNeg(output)
		u.CacheRead, u.CacheWrite, u.Reasoning = v.FlatRead, v.FlatWrite, v.FlatReasoning

		if details.Cached != nil {
			u.CacheRead = details.Cached
		}

		if details.Creation != nil {
			u.CacheWrite = details.Creation
		}

		if details.Written != nil {
			u.CacheWrite = details.Written
		}

		if outDetails.Reasoning != nil {
			u.Reasoning = outDetails.Reasoning
		}

		if input == nil && output == nil {
			// Some non-chat endpoints report only a total; don't invent its split.
			u.Total = count(v.Total)
		}
	}

	u.CacheRead = subset(u.CacheRead, count(u.Prompt))
	u.CacheWrite = subset(u.CacheWrite, count(u.Prompt)-count(u.CacheRead))
	u.Reasoning = subset(u.Reasoning, count(u.Completion))

	if u.Total == 0 {
		u.Total = count(u.Prompt) + count(u.Completion)
	}

	return &u, nil
}

func renderUsage(wire ID, u *Usage) map[string]any {
	if u == nil {
		return nil
	}

	if wire == AnthropicMessages {
		m := map[string]any{"input_tokens": max(0, count(u.Prompt)-count(u.CacheRead)-count(u.CacheWrite)), "output_tokens": count(u.Completion)}
		if u.CacheRead != nil {
			m["cache_read_input_tokens"] = *u.CacheRead
		}

		if u.CacheWrite != nil {
			m["cache_creation_input_tokens"] = *u.CacheWrite
		}

		return m
	}

	in, out := "input_tokens", "output_tokens"
	if wire == OpenAIChat {
		in, out = "prompt_tokens", "completion_tokens"
	}

	m := map[string]any{in: count(u.Prompt), out: count(u.Completion), "total_tokens": u.Total}

	if u.CacheRead != nil || u.CacheWrite != nil {
		d := map[string]int64{}
		if u.CacheRead != nil {
			d["cached_tokens"] = *u.CacheRead
		}

		if u.CacheWrite != nil {
			d["cache_write_tokens"] = *u.CacheWrite
		}

		m[in+"_details"] = d
	}

	if u.Reasoning != nil {
		m[out+"_details"] = map[string]int64{"reasoning_tokens": *u.Reasoning}
	}

	if u.Cost != nil {
		m["cost"] = *u.Cost
	}

	return m
}
