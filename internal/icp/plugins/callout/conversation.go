package callout

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

type conversationView struct {
	roots     map[string]any
	messages  []Message
	media     []MediaPart
	replace   []func(string)
	truncated bool
}

// Work on native message fields so an edit preserves extensions, media and
// number precision in a same-wire request.
func projectConversation(env protocol.Envelope, wire protocol.ID, policy state.PolicyItem) (*conversationView, error) {
	v := &conversationView{roots: map[string]any{}, messages: []Message{}, media: []MediaPart{}}

	limit := policy.MaxRequestBytes
	if limit == 0 {
		limit = 64 << 10
	}

	add := func(role string, content any, set func(string)) {
		parts := []MessagePart{}

		leaf := func(text string, write func(string)) {
			if len(text) > limit {
				v.truncated = true
				text = Prefix(text, limit)
				limit = 0
			} else {
				limit -= len(text)
			}

			parts = append(parts, MessagePart{ID: len(v.replace), Text: text})
			v.replace = append(v.replace, write)
		}
		recordMedia := func(part map[string]any, index int) {
			typ, _ := part["type"].(string)
			media := MediaPart{MessageIndex: len(v.messages), PartIndex: index, Type: typ}

			if source, ok := part["source"].(map[string]any); ok {
				if mime, ok := source["media_type"].(string); ok && len(mime) < 128 {
					media.MIME = mime
				}

				if data, ok := source["data"].(string); ok {
					media.Bytes = len(strings.TrimRight(data, "=")) * 6 / 8
				}
			}

			v.media = append(v.media, media)
		}
		switch value := content.(type) {
		case string:
			leaf(value, set)
		case []any:
			for i, raw := range value {
				part, _ := raw.(map[string]any)
				typ, _ := part["type"].(string)

				switch typ {
				case blockText, "input_text", "output_text":
					if text, ok := part[blockText].(string); ok {
						leaf(text, func(s string) { part[blockText] = s })
					}
				case "tool_result":
					switch nested := part["content"].(type) {
					case string:
						leaf(nested, func(s string) { part["content"] = s })
					case []any:
						for _, rawNested := range nested {
							nestedPart, _ := rawNested.(map[string]any)
							nestedType, _ := nestedPart["type"].(string)
							switch nestedType {
							case blockText, "input_text", "output_text":
								if text, ok := nestedPart[blockText].(string); ok {
									leaf(text, func(s string) { nestedPart[blockText] = s })
								}
							case "image", "image_url", "input_image", "input_audio", "input_file", "document":
								recordMedia(nestedPart, i)
							}
						}
					}
				case "image", "image_url", "input_image", "input_audio", "input_file", "document":
					recordMedia(part, i)
				}
			}
		}

		v.messages = append(v.messages, Message{Role: role, Parts: parts})
	}

	keys := []string{"system", "messages"}
	if wire == protocol.OpenAIResponses {
		keys = []string{"instructions", "input"}
	}

	for _, key := range keys {
		raw := env.Fields[key]
		if raw == nil {
			continue
		}
		var root any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()

		if err := dec.Decode(&root); err != nil {
			return nil, &proxy.HTTPError{Status: 400, Code: "invalid_request_error", Message: err.Error()}
		}

		v.roots[key] = root

		switch {
		case key == "system" || key == "instructions":
			add("system", root, func(s string) { v.roots[key] = s })
		case key == "input":
			if _, ok := root.(string); ok {
				add("user", root, func(s string) { v.roots[key] = s })
				continue
			}

			fallthrough
		default:
			items, _ := root.([]any)
			for _, item := range items {
				msg, _ := item.(map[string]any)
				role, ok := msg["role"].(string)

				if ok {
					add(role, msg["content"], func(s string) { msg["content"] = s })
				} else if key == "input" {
					typ, _ := msg["type"].(string)
					if typ == "function_call_output" {
						add("tool", msg["output"], func(s string) { msg["output"] = s })
					}
				}
			}
		}
	}

	if v.truncated && policy.OnOversize != "truncate" {
		return nil, policyFailure(413, "payload_too_large", "conversation text exceeds policy limit")
	}

	return v, nil
}
func (v *conversationView) edit(fields map[string]json.RawMessage, wire protocol.ID, mut map[string]json.RawMessage) error {
	if raw := mut["messages"]; raw != nil {
		var edits []replacement
		if json.Unmarshal(raw, &edits) != nil || edits == nil {
			return ErrUnavailable
		}

		seen := map[int]bool{}
		for _, e := range edits {
			if e.ID == nil || e.Text == nil || *e.ID < 0 || *e.ID >= len(v.replace) || seen[*e.ID] {
				return ErrUnavailable
			}

			seen[*e.ID] = true

			v.replace[*e.ID](*e.Text)
		}
	}

	if raw := mut["system_prompt_prefix"]; raw != nil {
		var prefix *string
		if json.Unmarshal(raw, &prefix) != nil || prefix == nil {
			return ErrUnavailable
		}

		switch wire {
		case protocol.OpenAIChat:
			old, _ := v.roots["messages"].([]any)
			v.roots["messages"] = append([]any{proxy.Record{"role": "system", "content": *prefix}}, old...)
		default:
			key := "system"
			if wire == protocol.OpenAIResponses {
				key = "instructions"
			}

			switch old := v.roots[key].(type) {
			case nil:
				v.roots[key] = *prefix
			case string:
				v.roots[key] = *prefix + old
			case []any:
				v.roots[key] = append([]any{proxy.Record{"type": blockText, blockText: *prefix}}, old...)
			default:
				return ErrUnavailable
			}
		}
	}

	for k, root := range v.roots {
		b, err := json.Marshal(root)
		if err != nil {
			return err
		}

		fields[k] = b
	}

	return nil
}
