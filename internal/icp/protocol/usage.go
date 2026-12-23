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

// Anthropic updates individual cumulative counters in message_delta. Retain each
// missing counter, including the uncached input from the initial message_start.
func decodeUsage(wire ID, raw json.RawMessage, prior *Usage) (*Usage, bool, error) {
	if isNull(raw) {
		return prior, false, nil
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
		Type              string
		Seconds           *float64
		ImageCount        *int64   `json:"image_count"`
		Cost              *float64 `json:"cost"`
	}

	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false, err
	}

	u := Usage{Cost: v.Cost}
	if v.Type == "duration" && v.Seconds != nil {
		u.Measures = append(u.Measures, Measure{"audio_duration", "seconds", *v.Seconds})
	}

	if v.ImageCount != nil {
		u.Measures = append(u.Measures, Measure{"image_count", "images", float64(*v.ImageCount)})
	}

	switch wire {
	case AnthropicMessages:
		if prior != nil {
			measures := u.Measures
			u = *prior
			u.Measures = append(append([]Measure(nil), prior.Measures...), measures...)

			if v.Cost != nil {
				u.Cost = v.Cost
			}
		}

		uncached := count(u.Prompt) - count(u.CacheRead) - count(u.CacheWrite)
		if v.Input != nil {
			uncached = count(v.Input)
		}

		if v.Output != nil {
			u.Completion = nonNeg(v.Output)
		}

		if v.CacheRead != nil {
			u.CacheRead = v.CacheRead
		}

		if v.CacheWrite != nil {
			u.CacheWrite = v.CacheWrite
		}

		if v.Input != nil || v.CacheRead != nil || v.CacheWrite != nil || u.Prompt != nil {
			prompt := uncached + count(u.CacheRead) + count(u.CacheWrite)
			u.Prompt = &prompt
		}

		u.Total = count(u.Prompt) + count(u.Completion)
	default:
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

	hasOutput := v.Output != nil || v.Completion != nil || (v.Input == nil && v.Prompt == nil && v.Total != nil && *v.Total > 0)

	return &u, hasOutput, nil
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
