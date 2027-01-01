package protocol

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

type wireObject = map[string]any

const toolErrorPrefix = "Tool error: "

func mediaPart(wire ID, b Block, role string) wireObject {
	if b.Kind == blockImage {
		switch wire {
		case AnthropicMessages:
			if b.Image.Data != "" {
				return wireObject{"type": blockImage, "source": wireObject{
					"type": "base64", "media_type": b.Image.MediaType, "data": b.Image.Data,
				}}
			}

			return wireObject{"type": blockImage, "source": wireObject{"type": "url", "url": b.Image.URL}}
		case OpenAIResponses:
			part := wireObject{"type": inputImage, "image_url": b.Image.DataURL()}
			if b.Image.Detail != "" {
				part["detail"] = b.Image.Detail
			}

			return part
		default:
			image := wireObject{"url": b.Image.DataURL()}
			if b.Image.Detail != "" {
				image["detail"] = b.Image.Detail
			}

			return wireObject{"type": "image_url", "image_url": image}
		}
	}

	kind := blockText
	if wire == OpenAIResponses {
		kind = "input_text"

		if b.Kind == blockRefusal {
			return wireObject{"type": blockRefusal, "refusal": b.Text}
		}

		if role == roleAssistant {
			return wireObject{"type": "output_text", "text": b.Text, "annotations": []any{}}
		}
	}

	return wireObject{"type": kind, "text": b.Text}
}

func toolOutput(wire ID, b Block) any {
	parts := b.Content
	// Chat and Responses have no is_error field. Keep failure visible in their tool output.
	if b.IsError && wire != AnthropicMessages {
		parts = append([]Block{{Kind: blockText, Text: toolErrorPrefix}}, parts...)
	}

	hasImage := slices.ContainsFunc(parts, func(p Block) bool { return p.Kind == blockImage })
	if hasImage && wire != OpenAIChat {
		out := make([]wireObject, 0, len(parts))
		for _, p := range parts {
			out = append(out, mediaPart(wire, p, roleUser))
		}

		return out
	}

	var text strings.Builder

	for _, p := range parts {
		if p.Kind != blockImage {
			text.WriteString(p.Text)
		}
	}

	return text.String()
}

func anthropicHistoryBlock(b Block, history bool) (wireObject, error) {
	switch b.Kind {
	case blockThink:
		signature, signed := b.Opaque.For(AnthropicMessages)
		// Some Messages upstreams require the thinking of a tool call in later turns. They accept it unsigned.
		if history && !signed && b.Text == "" {
			return nil, nil
		}

		o := wireObject{"type": blockThink, "thinking": b.Text}
		if signed {
			o["signature"] = signature
		}

		return o, nil
	case blockRedacted:
		data, ok := b.Opaque.For(AnthropicMessages)
		if !ok {
			return nil, nil
		}

		return wireObject{"type": blockRedacted, "data": data}, nil
	case blockCall:
		data := bytes.TrimSpace(b.Data)
		var input any = b.Data

		if len(data) == 0 && !history {
			input = wireObject{}
		} else if !json.Valid(data) || data[0] != '{' {
			// A model can emit malformed arguments, and the client replays them in every later turn.
			input = wireObject{"raw": string(b.Data)}
		}

		return wireObject{"type": blockCall, "id": b.ID, "name": b.Name, "input": input}, nil
	case blockResult:
		o := wireObject{"type": blockResult, "tool_use_id": b.ID, "content": toolOutput(AnthropicMessages, b)}
		if b.IsError {
			o["is_error"] = true
		}

		return o, nil
	default:
		return mediaPart(AnthropicMessages, b, roleUser), nil
	}
}

func renderChatMessage(m Message, history bool, toolImages *[]wireObject) []wireObject {
	var out, parts, calls []wireObject
	var thinking, refusal strings.Builder
	flush := func() {
		if len(parts)+len(calls)+thinking.Len()+refusal.Len() == 0 {
			return
		}

		if len(*toolImages) > 0 {
			if m.Role == roleUser {
				parts = append(*toolImages, parts...)
			} else {
				out = append(out, wireObject{"role": roleUser, "content": *toolImages})
			}

			*toolImages = nil
		}

		o := wireObject{"role": m.Role, "content": nil}
		if len(parts) == 1 && parts[0]["type"] == blockText {
			o["content"] = parts[0]["text"]
		} else if len(parts) > 0 {
			o["content"] = parts
		}

		if len(calls) > 0 {
			o["tool_calls"] = calls
		}

		if thinking.Len() > 0 {
			o["reasoning_content"] = thinking.String()
		}

		if refusal.Len() > 0 {
			o["refusal"] = refusal.String()
		}

		out = append(out, o)
		parts, calls = nil, nil

		thinking.Reset()
		refusal.Reset()
	}

	for _, b := range m.Blocks {
		switch b.Kind {
		case blockResult:
			flush()

			out = append(out, wireObject{"role": roleTool, "tool_call_id": b.ID, "content": toolOutput(OpenAIChat, b)})

			for _, p := range b.Content {
				if p.Kind == blockImage {
					*toolImages = append(*toolImages, mediaPart(OpenAIChat, p, roleUser))
				}
			}
		case blockCall:
			if b.Tool.Type == toolCustom {
				calls = append(calls, wireObject{"type": toolCustom, "id": b.ID, toolCustom: wireObject{"name": b.Tool.Name, "input": customText(string(b.Data))}})
			} else {
				calls = append(calls, wireObject{"type": typeFunction, "id": b.ID, "function": wireObject{"name": b.Name, "arguments": callArguments(b.Data, history)}})
			}
		case blockThink:
			thinking.WriteString(b.Text)
		case blockRedacted: // encrypted Anthropic data is meaningful only to Anthropic
		case blockRefusal:
			refusal.WriteString(b.Text)
		default:
			parts = append(parts, mediaPart(OpenAIChat, b, m.Role))
		}
	}

	// Chat requires content in an assistant message that has no tool calls.
	if history && m.Role == roleAssistant && len(m.Blocks) > 0 && len(parts)+len(calls) == 0 {
		parts = append(parts, wireObject{"type": blockText, "text": ""})
	}

	flush()

	return out
}

// responsesCallItem takes the raw text of a custom tool, or the arguments of any other tool.
func responsesCallItem(ref ToolRef, name, callID, text string) wireObject {
	item := wireObject{"type": itemCall, "name": name, "call_id": callID}
	if ref != (ToolRef{}) {
		item["name"] = ref.Name
	}

	if ref.Namespace != "" {
		item["namespace"] = ref.Namespace
	}

	switch ref.Type {
	case toolCustom:
		item["type"], item["input"] = itemCustomCall, text
	case toolSearch:
		delete(item, "name")

		item["type"], item["execution"] = itemSearchCall, "client"
		item["arguments"] = objectArguments(json.RawMessage(text))
	default:
		item["arguments"] = text
	}

	return item
}

func callArguments(raw json.RawMessage, history bool) string {
	if !history {
		return string(raw)
	}

	arguments := objectArguments(raw)
	if _, ok := arguments.(json.RawMessage); ok {
		return string(raw)
	}

	b, _ := MarshalNoEscape(arguments)

	return string(b)
}

// objectArguments wraps malformed arguments. The client replays them in every later turn.
func objectArguments(raw json.RawMessage) any {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return wireObject{}
	}

	if !json.Valid(trimmed) || trimmed[0] != '{' {
		return wireObject{"raw": string(raw)}
	}

	return raw
}

func renderResponseItems(m Message, history bool) []wireObject {
	var out, parts []wireObject
	flush := func() {
		if len(parts) > 0 {
			out = append(out, wireObject{"type": itemMessage, "role": m.Role, "content": parts})
			parts = nil
		}
	}

	for _, b := range m.Blocks {
		var item wireObject

		switch b.Kind {
		case blockCall:
			text := callArguments(b.Data, history)
			if b.Tool.Type == toolCustom {
				text = customText(text)
			}

			item = responsesCallItem(b.Tool, b.Name, b.ID, text)
		case blockResult:
			item = wireObject{"type": itemOutput, "call_id": b.ID, "output": toolOutput(OpenAIResponses, b)}
		case blockThink:
			encrypted, ok := b.Opaque.For(OpenAIResponses)
			if history && b.Text == "" && !ok {
				continue
			}

			summary := []wireObject{}
			if b.Text != "" {
				summary = append(summary, wireObject{"type": "summary_text", "text": b.Text})
			}

			item = wireObject{"type": itemReason, "summary": summary}
			if ok {
				item["encrypted_content"] = encrypted
			}
		case blockRedacted:
			continue
		default:
			parts = append(parts, mediaPart(OpenAIResponses, b, m.Role))
			continue
		}

		flush()

		out = append(out, item)
	}

	flush()

	return out
}

func renderAnthropic(msgs []Message, history bool) ([]wireObject, error) {
	out := []wireObject{}
	var content []wireObject
	var prevRole string
	var leading int // unsigned thinking blocks at the start of content
	flush := func() {
		if len(content) > 0 {
			out = append(out, wireObject{"role": prevRole, "content": content})
			content, leading = nil, 0
		}
	}

	for _, m := range msgs {
		var parts, unsigned []wireObject

		for _, b := range m.Blocks {
			if history && b.Kind == blockThink && m.Role != roleAssistant {
				continue
			}

			// Anthropic rejects blank text, which a model can produce next to a tool call.
			if history && m.Role == roleAssistant && b.Kind == blockText && strings.TrimSpace(b.Text) == "" {
				continue
			}

			p, err := anthropicHistoryBlock(b, history)
			if err != nil {
				return nil, err
			}

			if p == nil {
				continue
			}

			if history && b.Kind == blockThink && p["signature"] == nil {
				unsigned = append(unsigned, p)
			} else {
				parts = append(parts, p)
			}
		}

		if len(parts)+len(unsigned) == 0 {
			continue
		}

		if m.Role != prevRole {
			flush()

			prevRole = m.Role
		}

		content = append(slices.Insert(content, leading, unsigned...), parts...)
		leading += len(unsigned)
	}

	flush()

	return out, nil
}

func renderMessages(wire ID, msgs []Message, history bool) ([]wireObject, error) {
	if wire == AnthropicMessages {
		return renderAnthropic(msgs, history)
	}

	out := []wireObject{}
	var toolImages []wireObject

	for _, m := range msgs {
		switch wire {
		case OpenAIChat:
			out = append(out, renderChatMessage(m, history, &toolImages)...)
		case OpenAIResponses:
			out = append(out, renderResponseItems(m, history)...)
		}
	}

	if len(toolImages) > 0 {
		out = append(out, wireObject{"role": roleUser, "content": toolImages})
	}

	return out, nil
}
