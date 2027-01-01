package callout

import (
	"bytes"
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	blockInputText    = "input_text"
	blockSearchResult = "search_result"
	fieldSystem       = "system"
	fieldInstructions = "instructions"
	fieldInput        = "input"
)

type leafTarget struct {
	root, orig string
	path       []any
}

type pathEdit struct {
	path []any
	text string
}

type conversationView struct {
	roots     map[string]json.RawMessage
	messages  []Message
	media     []MediaPart
	leaves    []leafTarget
	truncated bool
}

type conversationProjector struct {
	view  *conversationView
	limit int
}

func setRawPaths(raw json.RawMessage, edits []pathEdit) (json.RawMessage, error) {
	if len(edits) == 0 {
		return nil, ErrUnavailable
	}

	if len(edits[0].path) == 0 {
		if len(edits) != 1 {
			return nil, ErrUnavailable
		}

		return protocol.MarshalNoEscape(edits[0].text)
	}

	first := edits[0].path[0]
	switch first.(type) {
	case int:
		groups := make(map[int][]pathEdit, len(edits))

		for _, edit := range edits {
			if len(edit.path) == 0 {
				return nil, ErrUnavailable
			}

			index, ok := edit.path[0].(int)

			if !ok {
				return nil, ErrUnavailable
			}

			groups[index] = append(groups[index], pathEdit{path: edit.path[1:], text: edit.text})
		}

		var arr []json.RawMessage

		if json.Unmarshal(raw, &arr) != nil || arr == nil {
			return nil, ErrUnavailable
		}

		for index, group := range groups {
			if index < 0 || index >= len(arr) {
				return nil, ErrUnavailable
			}

			var err error
			if arr[index], err = setRawPaths(arr[index], group); err != nil {
				return nil, err
			}
		}

		return protocol.MarshalNoEscape(arr)
	case string:
		groups := make(map[string][]pathEdit, len(edits))

		for _, edit := range edits {
			if len(edit.path) == 0 {
				return nil, ErrUnavailable
			}

			key, ok := edit.path[0].(string)

			if !ok {
				return nil, ErrUnavailable
			}

			groups[key] = append(groups[key], pathEdit{path: edit.path[1:], text: edit.text})
		}

		var obj map[string]json.RawMessage

		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			return nil, ErrUnavailable
		}

		for key, group := range groups {
			child, ok := obj[key]
			if !ok {
				return nil, ErrUnavailable
			}

			var err error
			if obj[key], err = setRawPaths(child, group); err != nil {
				return nil, err
			}
		}

		return protocol.MarshalNoEscape(obj)
	default:
		return nil, ErrUnavailable
	}
}

func (p *conversationProjector) leaf(parts *[]MessagePart, text, root string, path ...any) {
	orig := text

	if len(text) > p.limit {
		p.view.truncated = true
		text = Prefix(text, p.limit)
		p.limit = 0
	} else {
		p.limit -= len(text)
	}

	*parts = append(*parts, MessagePart{ID: len(p.view.leaves), Text: text})
	p.view.leaves = append(p.view.leaves, leafTarget{root: root, path: path, orig: orig})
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

func (p *conversationProjector) addSearchResult(parts *[]MessagePart, part map[string]any, index int, root string, path ...any) {
	for _, key := range []string{"title", "source"} {
		if text, ok := part[key].(string); ok {
			p.leaf(parts, text, root, append(slices.Clone(path), key)...)
		}
	}

	path = append(slices.Clone(path), "content")

	switch content := part["content"].(type) {
	case string:
		p.leaf(parts, content, root, path...)
	case []any:
		for j, raw := range content {
			// The Messages API allows only text here. Any other block could nest without a limit.
			if text, _ := raw.(map[string]any); text["type"] == blockText {
				p.addPart(parts, text, index, root, append(slices.Clone(path), j)...)
			}
		}
	}
}

func (p *conversationProjector) addNested(parts *[]MessagePart, part map[string]any, index int, root string, path ...any) {
	switch nested := part["content"].(type) {
	case string:
		p.leaf(parts, nested, root, path...)
	case []any:
		for j, rawNested := range nested {
			nestedPart, _ := rawNested.(map[string]any)
			p.addPart(parts, nestedPart, index, root, append(slices.Clone(path), j)...)
		}
	}
}

func (p *conversationProjector) addPart(parts *[]MessagePart, part map[string]any, index int, root string, path ...any) {
	switch part["type"] {
	case blockText, blockInputText, "output_text":
		if text, ok := part[blockText].(string); ok {
			p.leaf(parts, text, root, append(slices.Clone(path), blockText)...)
		}
	case blockSearchResult:
		p.addSearchResult(parts, part, index, root, path...)
	case "image", "image_url", "input_image", "input_audio", "input_file", "document":
		p.recordMedia(part, index)
	}
}

func (p *conversationProjector) add(role string, content any, root string, path ...any) {
	parts := []MessagePart{}

	switch value := content.(type) {
	case string:
		p.leaf(&parts, value, root, path...)
	case []any:
		for i, raw := range value {
			part, _ := raw.(map[string]any)
			if part["type"] == "tool_result" {
				p.addNested(&parts, part, i, root, append(slices.Clone(path), i, "content")...)
				continue
			}

			p.addPart(&parts, part, i, root, append(slices.Clone(path), i)...)
		}
	}

	p.view.messages = append(p.view.messages, Message{Role: role, Parts: parts})
}

func (p *conversationProjector) addItems(key string, root any) {
	items, _ := root.([]any)
	for i, item := range items {
		msg, _ := item.(map[string]any)
		role, ok := msg["role"].(string)

		if ok {
			p.add(role, msg["content"], key, i, "content")
			continue
		}

		if key == fieldInput {
			typ, _ := msg["type"].(string)
			if typ == "function_call_output" || typ == "custom_tool_call_output" {
				p.add("tool", msg["output"], key, i, "output")
			}
		}
	}
}

func (p *conversationProjector) addRoot(key string, root any) {
	if key == fieldSystem || key == fieldInstructions {
		p.add(fieldSystem, root, key)
		return
	}

	if key == fieldInput {
		if _, ok := root.(string); ok {
			p.add("user", root, key)
			return
		}
	}

	p.addItems(key, root)
}

type conversationProjection struct {
	view       *conversationView
	limit      int
	onOversize string
}

func (p *conversationProjection) get(env protocol.Envelope, wire protocol.ID, policy state.PolicyItem) (*conversationView, error) {
	limit := effectiveRequestBytes(policy)
	if p.view != nil && p.limit == limit && p.onOversize == policy.OnOversize {
		return p.view, nil
	}

	view, err := projectConversation(env, wire, policy)
	if err != nil {
		return nil, err
	}

	*p = conversationProjection{view: view, limit: limit, onOversize: policy.OnOversize}

	return view, nil
}

// Work on native message fields so an edit preserves extensions, media and
// number precision in a same-wire request.
func projectConversation(env protocol.Envelope, wire protocol.ID, policy state.PolicyItem) (*conversationView, error) {
	v := &conversationView{roots: map[string]json.RawMessage{}, messages: []Message{}, media: []MediaPart{}}
	projector := &conversationProjector{view: v, limit: effectiveRequestBytes(policy)}

	keys := []string{fieldSystem, "messages"}
	if wire == protocol.OpenAIResponses {
		keys = []string{fieldInstructions, fieldInput}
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

		v.roots[key] = raw

		projector.addRoot(key, root)
	}

	if v.truncated && policy.OnOversize != "truncate" {
		return nil, policyFailure(413, "payload_too_large", "conversation text exceeds policy limit")
	}

	return v, nil
}

func (v *conversationView) edit(fields map[string]json.RawMessage, wire protocol.ID, mut map[string]json.RawMessage) error {
	var edits []replacement
	if raw := mut["messages"]; raw != nil {
		if json.Unmarshal(raw, &edits) != nil || edits == nil {
			return ErrUnavailable
		}

		seen := map[int]bool{}

		for _, e := range edits {
			if e.ID == nil || e.Text == nil || *e.ID < 0 || *e.ID >= len(v.leaves) || seen[*e.ID] {
				return ErrUnavailable
			}

			seen[*e.ID] = true
		}
	}

	var prefix *string
	if raw := mut["system_prompt_prefix"]; raw != nil {
		if json.Unmarshal(raw, &prefix) != nil || prefix == nil {
			return ErrUnavailable
		}
	}

	working := maps.Clone(v.roots)
	byRoot := make(map[string][]pathEdit)

	for _, e := range edits {
		leaf := v.leaves[*e.ID]
		if *e.Text == leaf.orig {
			continue
		}

		byRoot[leaf.root] = append(byRoot[leaf.root], pathEdit{path: leaf.path, text: *e.Text})
	}

	for root, rootEdits := range byRoot {
		var err error
		if working[root], err = setRawPaths(working[root], rootEdits); err != nil {
			return err
		}
	}

	if prefix != nil {
		if err := applySystemPrefix(working, wire, *prefix); err != nil {
			return err
		}
	}

	for key, raw := range working {
		if !bytes.Equal(raw, v.roots[key]) {
			fields[key] = raw
		}
	}

	return nil
}

func applySystemPrefix(roots map[string]json.RawMessage, wire protocol.ID, prefix string) error {
	key, partType := fieldSystem, blockText
	if wire == protocol.OpenAIChat {
		key = "messages"
	} else if wire == protocol.OpenAIResponses {
		key, partType = fieldInstructions, blockInputText
	}

	raw := bytes.TrimSpace(roots[key])
	var next any

	switch {
	case len(raw) == 0 && wire != protocol.OpenAIChat:
		next = prefix
	case len(raw) > 0 && raw[0] == '"' && wire != protocol.OpenAIChat:
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return ErrUnavailable
		}

		next = prefix + text
	default:
		var items []json.RawMessage
		if len(raw) > 0 && (json.Unmarshal(raw, &items) != nil || items == nil) {
			return ErrUnavailable
		}

		entry := proxy.Record{"type": partType, blockText: prefix}
		if wire == protocol.OpenAIChat {
			entry = proxy.Record{"role": fieldSystem, "content": prefix}
		}

		first, err := protocol.MarshalNoEscape(entry)
		if err != nil {
			return err
		}

		next = append([]json.RawMessage{first}, items...)
	}

	if prefix == "" {
		return nil
	}

	var err error
	roots[key], err = protocol.MarshalNoEscape(next)

	return err
}
