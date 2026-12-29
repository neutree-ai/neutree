package callout

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const blockInputText = "input_text"

type conversationView struct {
	roots     map[string]any
	messages  []Message
	media     []MediaPart
	replace   []func(string)
	truncated bool
}

type conversationProjector struct {
	view  *conversationView
	limit int
}

func (p *conversationProjector) leaf(parts *[]MessagePart, text string, write func(string)) {
	if len(text) > p.limit {
		p.view.truncated = true
		text = Prefix(text, p.limit)
		p.limit = 0
	} else {
		p.limit -= len(text)
	}

	*parts = append(*parts, MessagePart{ID: len(p.view.replace), Text: text})
	p.view.replace = append(p.view.replace, write)
}

func (p *conversationProjector) recordMedia(part map[string]any, index int) {
	typ, _ := part["type"].(string)
	media := MediaPart{MessageIndex: len(p.view.messages), PartIndex: index, Type: typ}

	if source, ok := part["source"].(map[string]any); ok {
		if mime, ok := source["media_type"].(string); ok && len(mime) < 128 {
			media.MIME = mime
		}

		if data, ok := source["data"].(string); ok {
			media.Bytes = len(strings.TrimRight(data, "=")) * 6 / 8
		}
	}

	p.view.media = append(p.view.media, media)
}

func (p *conversationProjector) addNested(parts *[]MessagePart, part map[string]any, index int) {
	switch nested := part["content"].(type) {
	case string:
		p.leaf(parts, nested, func(s string) { part["content"] = s })
	case []any:
		for _, rawNested := range nested {
			nestedPart, _ := rawNested.(map[string]any)
			nestedType, _ := nestedPart["type"].(string)

			switch nestedType {
			case blockText, blockInputText, "output_text":
				if text, ok := nestedPart[blockText].(string); ok {
					p.leaf(parts, text, func(s string) { nestedPart[blockText] = s })
				}
			case "image", "image_url", "input_image", "input_audio", "input_file", "document":
				p.recordMedia(nestedPart, index)
			}
		}
	}
}

func (p *conversationProjector) add(role string, content any, set func(string)) {
	parts := []MessagePart{}
	switch value := content.(type) {
	case string:
		p.leaf(&parts, value, set)
	case []any:
		for i, raw := range value {
			part, _ := raw.(map[string]any)
			typ, _ := part["type"].(string)

			switch typ {
			case blockText, blockInputText, "output_text":
				if text, ok := part[blockText].(string); ok {
					p.leaf(&parts, text, func(s string) { part[blockText] = s })
				}
			case "tool_result":
				p.addNested(&parts, part, i)
			case "image", "image_url", "input_image", "input_audio", "input_file", "document":
				p.recordMedia(part, i)
			}
		}
	}

	p.view.messages = append(p.view.messages, Message{Role: role, Parts: parts})
}

func (p *conversationProjector) addItems(key string, root any) {
	items, _ := root.([]any)
	for _, item := range items {
		msg, _ := item.(map[string]any)
		role, ok := msg["role"].(string)

		if ok {
			p.add(role, msg["content"], func(s string) { msg["content"] = s })
			continue
		}

		if key == "input" {
			typ, _ := msg["type"].(string)
			if typ == "function_call_output" {
				p.add("tool", msg["output"], func(s string) { msg["output"] = s })
			}
		}
	}
}

func (p *conversationProjector) addRoot(key string, root any) {
	if key == "system" || key == "instructions" {
		p.add("system", root, func(s string) { p.view.roots[key] = s })
		return
	}

	if key == "input" {
		if _, ok := root.(string); ok {
			p.add("user", root, func(s string) { p.view.roots[key] = s })
			return
		}
	}

	p.addItems(key, root)
}

// Work on native message fields so an edit preserves extensions, media and
// number precision in a same-wire request.
func projectConversation(env protocol.Envelope, wire protocol.ID, policy state.PolicyItem) (*conversationView, error) {
	v := &conversationView{roots: map[string]any{}, messages: []Message{}, media: []MediaPart{}}

	limit := policy.MaxRequestBytes
	if limit == 0 {
		limit = state.DefaultMaxRequestBytes
	}

	projector := &conversationProjector{view: v, limit: limit}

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

		if root == nil {
			continue
		}

		v.roots[key] = root

		projector.addRoot(key, root)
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
			partType := blockText

			if wire == protocol.OpenAIResponses {
				key = "instructions"
				partType = blockInputText
			}

			switch old := v.roots[key].(type) {
			case nil:
				v.roots[key] = *prefix
			case string:
				v.roots[key] = *prefix + old
			case []any:
				v.roots[key] = append([]any{proxy.Record{"type": partType, blockText: *prefix}}, old...)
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
