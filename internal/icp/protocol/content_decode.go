package protocol

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

const (
	blockText     = "text"
	blockImage    = "image"
	blockThink    = "thinking"
	blockRedacted = "redacted_thinking"
	blockCall     = "tool_use"
	blockResult   = "tool_result"
	blockRefusal  = "refusal"
	roleAssistant = "assistant"
	roleUser      = "user"
	roleTool      = "tool"
	roleSystem    = "system"
	itemCall      = "function_call"
	itemOutput    = "function_call_output"
	itemReason    = "reasoning"
	itemMessage   = "message"
	itemReference = "item_reference"
	typeFunction  = "function"

	omittedContent = "[Unsupported content omitted]"
)

type contentPart struct {
	Type, Text, Thinking, Signature, Data, Refusal, ID, Name, Detail string
	Input, Content                                                   json.RawMessage
	UseID                                                            string          `json:"tool_use_id"`
	ToolName                                                         string          `json:"tool_name"`
	IsError                                                          bool            `json:"is_error"`
	ImageURL                                                         json.RawMessage `json:"image_url"`
	Source                                                           struct {
		Type, URL, Data string
		MediaType       string `json:"media_type"`
	}
}

type invalidImageError struct{}

func (*invalidImageError) Error() string {
	return "image must use http(s) or a base64 image data URL"
}

func imageBlock(wire ID, p contentPart) (Block, error) {
	var image Image

	if p.Type == "image_url" {
		// Some Anthropic clients send the Chat image part.
		wire = OpenAIChat
	}

	if wire != AnthropicMessages && isNull(p.ImageURL) {
		return Block{}, &invalidImageError{}
	}

	switch wire {
	case AnthropicMessages:
		switch p.Source.Type {
		case "url":
			image.URL = p.Source.URL
		case "base64":
			image.MediaType, image.Data = p.Source.MediaType, p.Source.Data
		}
	case OpenAIChat:
		var im struct{ URL, Detail string }

		out := any(&im)
		if p.ImageURL[0] == '"' {
			out = &im.URL
		}

		if err := json.Unmarshal(p.ImageURL, out); err != nil {
			return Block{}, err
		}

		image = parseImageURL(im.URL)
		image.Detail = im.Detail
	case OpenAIResponses:
		var link string
		if err := json.Unmarshal(p.ImageURL, &link); err != nil {
			return Block{}, err
		}

		image = parseImageURL(link)
		image.Detail = p.Detail
	}

	if image.Data != "" {
		if !strings.HasPrefix(image.MediaType, "image/") || strings.Contains(image.MediaType, ",") {
			return Block{}, &invalidImageError{}
		}
	} else if err := validateImageLink(image.URL); err != nil {
		return Block{}, err
	}

	return Block{Kind: blockImage, Image: image}, nil
}

func parseImageURL(link string) Image {
	if header, data, ok := strings.Cut(link, ","); ok && strings.HasPrefix(header, "data:image/") && strings.HasSuffix(header, ";base64") && data != "" {
		return Image{MediaType: strings.TrimPrefix(strings.TrimSuffix(header, ";base64"), "data:"), Data: data}
	}

	return Image{URL: link}
}

func validateImageLink(link string) error {
	if header, data, ok := strings.Cut(link, ","); ok && strings.HasPrefix(header, "data:image/") && strings.HasSuffix(header, ";base64") && data != "" {
		return nil
	}

	u, err := url.Parse(link)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return &invalidImageError{}
	}

	return nil
}

func toolArguments(raw json.RawMessage) json.RawMessage {
	if isNull(raw) {
		return json.RawMessage("{}")
	}

	return raw
}

// contentDecoder omits content the IR cannot carry. The decision for an item depends only on
// that item and earlier ones, so a longer conversation keeps the prefix of a shorter one.
type contentDecoder struct {
	wire         ID
	dropped      *Dropped
	omitted      int // number of dropped parts
	droppedCalls map[string]bool
	tools        *toolSet // nil when decoding a response, where a tool result has no meaning
}

// call keeps the client identity of a tool in a response. History reaches the upstream as functions.
func (d *contentDecoder) call(id, kind, namespace, name string, arguments json.RawMessage) Block {
	b := Block{Kind: blockCall, ID: id, Data: arguments}
	if d.tools == nil {
		b.Name, b.Tool = flatToolName(namespace, name), namespacedRef(kind, namespace, name)
	} else {
		b.Name = requestToolName(d.wire, kind, namespace, name)
	}

	return b
}

func (d *contentDecoder) responsesCall(it messageItem) (Block, error) {
	switch it.Type {
	case itemCustomCall:
		return d.call(it.CallID, toolCustom, it.Namespace, it.Name, json.RawMessage(customArguments(it.Input))), nil
	case itemSearchCall:
		return d.call(it.CallID, toolSearch, "", toolSearch, toolArguments(it.Arguments)), nil
	default:
		var arguments string
		if !isNull(it.Arguments) {
			if err := json.Unmarshal(it.Arguments, &arguments); err != nil {
				return Block{}, err
			}
		}

		return d.call(it.CallID, "", it.Namespace, it.Name, toolArguments(json.RawMessage(arguments))), nil
	}
}

// loadTools declares the tools that a conversation added after its start.
func (d *contentDecoder) loadTools(it messageItem) (Message, error) {
	if d.tools == nil {
		d.dropped.add("input." + it.Type)
		return Message{}, nil
	}

	names, err := d.tools.add(it.Tools, "")
	if err != nil || it.Type == itemMoreTools {
		return Message{}, err
	}

	if it.CallID == "" || d.droppedCalls[it.CallID] {
		d.dropped.add("input." + it.Type)
		return Message{}, nil
	}

	text := "No tools found."
	if len(names) > 0 {
		text = toolsFound(names)
	}

	return Message{roleUser, []Block{{Kind: blockResult, ID: it.CallID, Content: []Block{{Kind: blockText, Text: text}}}}}, nil
}

func toolsFound(names []string) string {
	return "Tools now available: " + strings.Join(names, ", ")
}

func (d *contentDecoder) drop(feature string) {
	d.dropped.add(feature)

	d.omitted++
}

func (d *contentDecoder) dropCall(feature, id string) {
	d.drop(feature)

	if id != "" {
		if d.droppedCalls == nil {
			d.droppedCalls = make(map[string]bool)
		}

		d.droppedCalls[id] = true
	}
}

var (
	knownParts = []string{
		blockText, "input_text", "output_text", blockImage, "image_url", inputImage,
		blockRefusal, blockThink, blockRedacted, blockCall, blockResult,
	}
	knownItems = []string{
		"", itemMessage, itemCall, itemOutput, itemReason,
		itemCustomCall, itemCustomOutput, itemSearchCall, itemSearchOutput, itemMoreTools,
	}
)

func decodeList[T any](raw json.RawMessage, known []string) ([]T, error) {
	var list []T

	err := json.Unmarshal(raw, &list)
	if err == nil {
		return list, nil
	}

	// An object that will be dropped can reuse a field name with another type.
	var raws []json.RawMessage
	if json.Unmarshal(raw, &raws) != nil {
		return nil, err
	}

	list = slices.Grow(list[:0], len(raws))[:len(raws)]
	clear(list)

	for i, item := range raws {
		if err := decodeKnown(item, &list[i], known); err != nil {
			return nil, err
		}
	}

	return list, nil
}

// decodeKnown ignores a field type mismatch when the object is not of a known type.
func decodeKnown(raw json.RawMessage, out any, known []string) error {
	err := json.Unmarshal(raw, out)
	if err == nil {
		return nil
	}

	var head struct{ Type string }
	if json.Unmarshal(raw, &head) != nil || slices.Contains(known, head.Type) {
		return err
	}

	return nil
}

func (d *contentDecoder) parts(raw json.RawMessage, nested bool) ([]Block, error) {
	wire := d.wire

	if isNull(raw) {
		return nil, nil
	}

	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}

		return []Block{{Kind: blockText, Text: text}}, nil
	}

	parts, err := decodeList[contentPart](raw, knownParts)
	if err != nil {
		return nil, err
	}
	var blocks []Block
	var found []string

	for _, p := range parts {
		if nested && p.Type == "tool_reference" && p.ToolName != "" {
			found = append(found, p.ToolName)
			continue
		}

		b := Block{Kind: p.Type, Opaque: Opaque{Wire: wire}}

		switch p.Type {
		case blockText, "input_text", "output_text":
			b.Kind, b.Text = blockText, p.Text
		case blockImage, "image_url", inputImage:
			im, err := imageBlock(wire, p)
			if err != nil {
				var invalid *invalidImageError
				if !errors.As(err, &invalid) {
					return nil, err
				}

				d.drop("content." + p.Type)

				continue
			}

			b = im
		case blockRefusal:
			b.Text = p.Refusal
		case blockThink:
			b.Text, b.Opaque.Data = p.Thinking, p.Signature
		case blockRedacted:
			b.Opaque.Data = p.Data
		case blockCall:
			b.ID, b.Name, b.Data = p.ID, p.Name, toolArguments(p.Input)
		case blockResult:
			if nested || d.tools == nil {
				d.drop("content.tool_result." + p.Type)
				continue
			}

			inside, err := d.result(p.Content, true)
			if err != nil {
				return nil, err
			}

			b.ID, b.IsError, b.Content = p.UseID, p.IsError, inside
		default:
			if p.Type == itemReference {
				return nil, &UnsupportedError{p.Type}
			}

			d.drop("content." + p.Type)

			continue
		}

		blocks = append(blocks, b)
	}

	if len(found) > 0 {
		text := toolsFound(found)
		if len(blocks) > 0 {
			text = "\n" + text
		}

		blocks = append(blocks, Block{Kind: blockText, Text: text})
	}

	return blocks, nil
}

func hasContent(parts []Block) bool {
	return slices.ContainsFunc(parts, func(b Block) bool { return b.Kind != blockText || b.Text != "" })
}

// result reads the output of a tool. An empty output would tell the model that the tool found nothing.
func (d *contentDecoder) result(raw json.RawMessage, nested bool) ([]Block, error) {
	omitted := d.omitted

	parts, err := d.parts(raw, nested)
	if err == nil && d.omitted > omitted && !hasContent(parts) {
		parts = []Block{{Kind: blockText, Text: omittedContent}}
	}

	return parts, err
}

type messageItem struct {
	Type, Role, Name, Namespace, Input, Reasoning, Refusal string
	Arguments, Content, Output, Tools                      json.RawMessage
	CallID                                                 string `json:"call_id"`
	ToolID                                                 string `json:"tool_call_id"`
	ReasonContent                                          string `json:"reasoning_content"`
	Encrypted                                              string `json:"encrypted_content"`
	Summary                                                []struct{ Text string }
	Calls                                                  []struct {
		ID, Type string
		Function struct{ Name, Arguments string }
		Custom   struct{ Name, Input string }
	} `json:"tool_calls"`
}

// message returns a zero Message for an item the IR cannot carry.
func (d *contentDecoder) message(raw json.RawMessage) (Message, error) {
	wire := d.wire

	var it messageItem
	if err := decodeKnown(raw, &it, knownItems); err != nil {
		return Message{}, err
	}

	if wire == OpenAIResponses && it.Type != "" && it.Type != itemMessage {
		return d.responsesItem(it)
	}

	if it.Role == roleTool && d.droppedCalls[it.ToolID] {
		d.dropped.add("messages." + roleTool)
		return Message{}, nil
	}

	omitted := d.omitted
	read := d.parts

	if it.Role == roleTool {
		read = d.result
	}

	parts, err := read(it.Content, false)
	if err != nil {
		return Message{}, err
	}

	if wire == AnthropicMessages {
		for i := range parts {
			if parts[i].Kind != blockCall {
				continue
			}

			var compact bytes.Buffer

			if err := json.Compact(&compact, parts[i].Data); err != nil {
				return Message{}, err
			}

			parts[i].Data = compact.Bytes()
		}
	}

	switch it.Role {
	case roleTool:
		return Message{roleUser, []Block{{Kind: blockResult, ID: it.ToolID, Content: parts}}}, nil
	case "developer":
		it.Role = roleSystem
	case "ctx", "msg": // aliases that some Anthropic clients send
		it.Role = roleUser
	case roleUser, roleAssistant, roleSystem:
	default:
		return Message{}, fmt.Errorf("invalid message role %q", it.Role)
	}

	it.Reasoning = cmp.Or(it.ReasonContent, it.Reasoning)

	if it.Reasoning != "" {
		parts = append([]Block{{Kind: blockThink, Text: it.Reasoning, Opaque: Opaque{Wire: wire}}}, parts...)
	}

	if it.Refusal != "" {
		parts = append(parts, Block{Kind: blockRefusal, Text: it.Refusal})
	}

	for _, call := range it.Calls {
		switch call.Type {
		case "", typeFunction:
			parts = append(parts, d.call(call.ID, "", "", call.Function.Name, toolArguments(json.RawMessage(call.Function.Arguments))))
		case toolCustom:
			parts = append(parts, d.call(call.ID, toolCustom, "", call.Custom.Name, json.RawMessage(customArguments(call.Custom.Input))))
		default:
			d.dropCall("tool_calls."+call.Type, call.ID)
		}
	}

	if d.tools != nil && d.omitted > omitted && !hasContent(parts) {
		// Without this message the upstream gets an empty conversation or one that ends with the assistant.
		switch it.Role {
		case roleUser:
			parts = []Block{{Kind: blockText, Text: omittedContent}}
		case roleAssistant:
			parts = []Block{{Kind: blockText}}
		}
	}

	return Message{it.Role, parts}, nil
}

// responsesItem decodes a Responses item that is not a message.
func (d *contentDecoder) responsesItem(it messageItem) (Message, error) {
	switch it.Type {
	case itemCall, itemCustomCall, itemSearchCall:
		// A server runs its own tool search and gives it no call ID.
		if it.Type == itemSearchCall && it.CallID == "" {
			d.drop("input." + it.Type)

			return Message{}, nil
		}

		call, err := d.responsesCall(it)

		return Message{roleAssistant, []Block{call}}, err
	case itemSearchOutput, itemMoreTools:
		return d.loadTools(it)
	case itemOutput, itemCustomOutput:
		if d.tools == nil || it.CallID == "" || d.droppedCalls[it.CallID] {
			d.dropped.add("input." + it.Type)
			return Message{}, nil
		}

		content, err := d.result(it.Output, true)

		return Message{roleUser, []Block{{Kind: blockResult, ID: it.CallID, Content: content}}}, err
	case itemReason:
		parts := it.Summary
		if len(parts) == 0 && !isNull(it.Content) {
			if err := json.Unmarshal(it.Content, &parts); err != nil {
				return Message{}, err
			}
		}

		texts := make([]string, 0, len(parts))
		for _, p := range parts {
			texts = append(texts, p.Text)
		}

		return Message{roleAssistant, []Block{{Kind: blockThink, Text: strings.Join(texts, "\n"), Opaque: Opaque{Wire: d.wire, Data: it.Encrypted}}}}, nil
	case itemReference:
		return Message{}, &UnsupportedError{it.Type}
	default:
		d.dropCall("input."+it.Type, it.CallID)
		return Message{}, nil
	}
}

func (d *contentDecoder) messages(items json.RawMessage) ([]Message, error) {
	var raws []json.RawMessage
	if err := json.Unmarshal(items, &raws); err != nil {
		return nil, err
	}
	var msgs []Message

	for _, raw := range raws {
		msg, err := d.message(raw)
		if err != nil {
			return nil, err
		}

		if msg.Role == "" {
			continue
		}
		// Responses splits a single assistant turn into separate reasoning, message and call items.
		if d.wire == OpenAIResponses && msg.Role == roleAssistant && len(msgs) > 0 && msgs[len(msgs)-1].Role == roleAssistant {
			msgs[len(msgs)-1].Blocks = append(msgs[len(msgs)-1].Blocks, msg.Blocks...)
		} else {
			msgs = append(msgs, msg)
		}
	}

	return msgs, nil
}
