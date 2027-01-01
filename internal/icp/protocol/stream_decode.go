package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
)

const (
	evMeta             = "meta"
	evBlock            = "block"
	evBlockEnd         = "block_end"
	evEnd              = "end"
	evError            = "error"
	chatDone           = "[DONE]"
	responseIncomplete = "response.incomplete"
	responseItemAdded  = "response.output_item.added"
	responseItemDone   = "response.output_item.done"
)

type streamDecoder struct {
	wire    ID
	meta    Event
	ended   bool
	sawTool bool
	// Responses indexes parts within an item. Chat indexes only tool calls.
	items           map[int]*decodedItem
	next, chatIndex int
	chatKind        string
	customCalls     map[int]bool // open Chat custom calls, whose JSON arguments still need an end
	skipped         map[int]bool // Anthropic blocks the IR cannot carry
	strict          bool         // fail on content the IR cannot carry
}

type decodedItem struct {
	parts   map[int]int
	hasArgs bool
}

func (c wireCodec) NewStreamDecoder() StreamDecoder {
	return newDecoder(ID(c))
}

func newDecoder(wire ID) *streamDecoder {
	return &streamDecoder{wire: wire, meta: Event{Kind: evMeta}, items: make(map[int]*decodedItem)}
}

func (d *streamDecoder) Finish() error {
	if !d.ended {
		return io.ErrUnexpectedEOF
	}

	return nil
}

func (d *streamDecoder) Push(f Frame, emit func(Event) error) error {
	events, err := d.decode(f)
	if err != nil {
		return err
	}

	for _, ev := range events {
		if err := emit(ev); err != nil {
			return err
		}
	}

	return nil
}

func (d *streamDecoder) skip(feature string) ([]Event, error) {
	if d.strict {
		return nil, &UnsupportedError{feature}
	}

	return nil, nil
}

func (d *streamDecoder) decode(f Frame) ([]Event, error) {
	if !f.HasData || d.ended {
		return nil, nil
	}

	switch d.wire {
	case OpenAIChat:
		return d.chat(f)
	case AnthropicMessages:
		return d.anthropic(f)
	default:
		return d.responses(f)
	}
}

// Native relays keep unknown provider blocks on the wire.
type wireStreamObserver struct{ *streamDecoder }

func (c wireCodec) NewStreamObserver(StreamOptions) StreamObserver {
	return wireStreamObserver{newDecoder(ID(c))}
}
func (o wireStreamObserver) Push(f Frame, emit func(Event) error) (bool, error) {
	events, err := o.decode(f)
	if err != nil {
		return false, err
	}

	for _, ev := range events {
		if ev.Kind == evBlock {
			switch ev.Delta.Kind {
			case blockText, blockThink, blockRefusal:
				ev.GeneratedBytes = len(ev.Delta.Text)
			case blockCall:
				ev.GeneratedBytes = len(ev.Delta.Arguments)
			}
		}

		if err := emit(ev); err != nil {
			return false, err
		}
	}

	return true, nil
}

func (d *streamDecoder) terminal(message string) Event {
	d.ended = true
	ev := d.meta
	ev.Kind = evEnd

	if message != "" {
		ev.Kind = evError
		ev.FinishReason = evError
		ev.Err = message
	} else if ev.FinishReason == "" {
		ev.FinishReason = finishStop
		if d.sawTool {
			ev.FinishReason = finishTools
		}
	}

	return ev
}

func (d *streamDecoder) part(item, part int) int {
	it := d.items[item]
	if it == nil {
		it = &decodedItem{parts: make(map[int]int)}
		d.items[item] = it
	}

	if n, ok := it.parts[part]; ok {
		return n
	}

	n := d.next
	d.next++
	it.parts[part] = n

	return n
}

func (d *streamDecoder) block(index int, b Delta) Event {
	if b.Opaque.Data != "" {
		b.Opaque.Wire = d.wire
	}

	if b.Kind == blockCall {
		d.sawTool = true
	}

	return Event{Kind: evBlock, Index: index, Delta: b}
}

func (d *streamDecoder) metadata(id, model string, usage json.RawMessage, finalFrame bool) (Event, error) {
	if id != "" {
		d.meta.ID = id
	}

	if model != "" {
		d.meta.Model = model
	}

	if !isNull(usage) {
		u, err := decodeUsage(d.wire, usage, d.meta.Usage)
		if err != nil {
			return Event{}, err
		}

		d.meta.Usage = u
		d.meta.UsageFinal = finalFrame && hasUsageOutput(u)
	}

	return d.meta, nil
}

type chatDelta struct {
	Content, Reasoning, Refusal string
	ReasoningContent            string `json:"reasoning_content"`
	ToolCalls                   []struct {
		Index    int
		ID       string
		Function struct{ Name, Arguments string }
		Custom   *struct{ Name, Input string }
	} `json:"tool_calls"`
}

func (d *streamDecoder) chat(f Frame) ([]Event, error) {
	if bytes.Equal(f.Data, []byte(chatDone)) {
		return []Event{d.terminal("")}, nil
	}
	var chunk struct {
		ID, Model string
		Usage     json.RawMessage
		Error     *wireError
		Choices   []struct {
			Index  int
			Delta  chatDelta
			Finish string `json:"finish_reason"`
		}
	}

	if err := json.Unmarshal(f.Data, &chunk); err != nil {
		return nil, err
	}

	if chunk.Error != nil {
		return []Event{d.failed(*chunk.Error)}, nil
	}

	finished := len(chunk.Choices) == 0

	for _, choice := range chunk.Choices {
		if choice.Finish != "" {
			finished = true
			break
		}
	}

	m, err := d.metadata(chunk.ID, chunk.Model, chunk.Usage, finished)
	if err != nil {
		return nil, err
	}

	// The usual chunk carries its metadata and one delta.
	out := append(make([]Event, 0, 2), m)

	for _, choice := range chunk.Choices {
		if choice.Index != 0 {
			return nil, fmt.Errorf("multiple streaming choices are unsupported")
		}

		delta := choice.Delta
		if delta.ReasoningContent != "" {
			delta.Reasoning = delta.ReasoningContent
		}

		for _, b := range []Delta{{Kind: blockThink, Text: delta.Reasoning}, {Kind: blockText, Text: delta.Content}, {Kind: blockRefusal, Text: delta.Refusal}} {
			if b.Text != "" {
				if d.chatKind != b.Kind {
					if d.chatKind != "" {
						out = append(out, Event{Kind: evBlockEnd, Index: d.chatIndex})
					}

					d.chatKind, d.chatIndex = b.Kind, d.next
					d.next++
				}

				out = append(out, d.block(d.chatIndex, b))
			}
		}

		if len(delta.ToolCalls) > 0 && d.chatKind != "" {
			out = append(out, Event{Kind: evBlockEnd, Index: d.chatIndex})
			d.chatKind = ""
		}

		for _, call := range delta.ToolCalls {
			b := Delta{Kind: blockCall, ID: call.ID, Name: call.Function.Name, Arguments: call.Function.Arguments}
			index := d.part(0, call.Index)

			if call.Custom != nil {
				b.Name, b.Tool = call.Custom.Name, ToolRef{Type: toolCustom, Name: call.Custom.Name}
				b.Arguments = escapeString(call.Custom.Input)

				if !d.customCalls[index] {
					if d.customCalls == nil {
						d.customCalls = make(map[int]bool)
					}

					d.customCalls[index] = true
					b.Arguments = customOpen + b.Arguments
				}
			}

			out = append(out, d.block(index, b))
		}

		if choice.Finish != "" {
			for _, index := range slices.Sorted(maps.Keys(d.customCalls)) {
				out = append(out, d.block(index, Delta{Kind: blockCall, Arguments: customClose}))
			}

			d.customCalls = nil
			d.meta.FinishReason = decodeFinish(choice.Finish)
			out = append(out, d.meta)
		}
	}

	return out, nil
}

func (d *streamDecoder) failed(e wireError) Event {
	code := e.kind()

	if e.Message == "" {
		e.Message = "upstream stream failed"
	}

	ev := d.terminal(e.Message)
	ev.ErrCode = code

	return ev
}

type streamHeader struct {
	ID, Model         string
	Usage             json.RawMessage
	Error             wireError
	IncompleteDetails struct{ Reason string } `json:"incomplete_details"`
}

func (d *streamDecoder) anthropic(f Frame) ([]Event, error) {
	var a struct {
		Type    string
		Index   int
		Message streamHeader
		Usage   json.RawMessage
		Error   wireError
		Block   struct {
			Type, ID, Name, Text, Thinking, Signature, Data string
			Input                                           json.RawMessage
		} `json:"content_block"`
		Delta struct {
			Type, Text, Thinking, Signature string
			JSON                            string `json:"partial_json"`
			Finish                          string `json:"stop_reason"`
		}
	}

	if err := json.Unmarshal(f.Data, &a); err != nil {
		return nil, err
	}

	if a.Type == "" {
		a.Type = f.Name
	}
	var ev Event

	var err error

	switch a.Type {
	case "message_start":
		ev, err = d.metadata(a.Message.ID, a.Message.Model, a.Message.Usage, false)
	case "message_delta":
		d.meta.FinishReason = decodeFinish(a.Delta.Finish)
		ev, err = d.metadata("", "", a.Usage, true)
	case "message_stop":
		ev = d.terminal("")
	case evError:
		ev = d.failed(a.Error)
	case "content_block_start":
		b := Delta{Kind: a.Block.Type, Text: a.Block.Text, ID: a.Block.ID, Name: a.Block.Name, Opaque: Opaque{Data: a.Block.Signature}}
		switch b.Kind {
		case blockText:
		case blockThink:
			b.Text = a.Block.Thinking
		case blockRedacted:
			b.Opaque = Opaque{Data: a.Block.Data}
		case blockCall:
			if len(a.Block.Input) > 0 && !bytes.Equal(a.Block.Input, []byte("{}")) {
				b.Arguments = string(a.Block.Input)
			}
		default:
			if d.skipped == nil {
				d.skipped = make(map[int]bool)
			}

			d.skipped[a.Index] = true

			return d.skip(b.Kind)
		}

		ev = d.block(a.Index, b)
	case "content_block_delta":
		if d.skipped[a.Index] {
			return nil, nil
		}

		var b Delta

		switch a.Delta.Type {
		case "text_delta":
			b = Delta{Kind: blockText, Text: a.Delta.Text}
		case "thinking_delta", "signature_delta":
			b = Delta{Kind: blockThink, Text: a.Delta.Thinking, Opaque: Opaque{Data: a.Delta.Signature}}
		case "input_json_delta":
			b = Delta{Kind: blockCall, Arguments: a.Delta.JSON}
		default:
			return nil, nil
		}

		ev = d.block(a.Index, b)
	case "content_block_stop":
		if d.skipped[a.Index] {
			return nil, nil
		}

		ev = Event{Kind: evBlockEnd, Index: a.Index}
	default:
		return nil, nil
	}

	return []Event{ev}, err
}

type responseChunk struct {
	Type, Delta, Message, Arguments string
	Error                           wireError
	Code                            json.RawMessage
	Response                        streamHeader
	Item                            struct {
		Type, Name, Namespace, Input string
		Arguments                    json.RawMessage // an object in tool_search_call
		CallID                       string          `json:"call_id"`
		Encrypted                    string          `json:"encrypted_content"`
	}
	Index   int `json:"output_index"`
	Part    int `json:"content_index"`
	Summary int `json:"summary_index"`
}

// call returns a zero Delta for an item that is not a client tool call.
func (r responseChunk) call() Delta {
	b := Delta{Kind: blockCall, ID: r.Item.CallID, Name: flatToolName(r.Item.Namespace, r.Item.Name)}

	switch r.Item.Type {
	case itemCall:
		b.Tool = namespacedRef("", r.Item.Namespace, r.Item.Name)
		// Keep an unexpected type visible instead of failing the relay.
		if json.Unmarshal(r.Item.Arguments, &b.Arguments) != nil {
			b.Arguments = string(r.Item.Arguments)
		}
	case itemCustomCall:
		b.Tool = namespacedRef(toolCustom, r.Item.Namespace, r.Item.Name)
	case itemSearchCall:
		b.Name, b.Tool, b.Arguments = toolSearch, namespacedRef(toolSearch, "", toolSearch), string(r.Item.Arguments)
	default:
		return Delta{}
	}

	return b
}

func (d *streamDecoder) responses(f Frame) ([]Event, error) {
	var r responseChunk

	if err := json.Unmarshal(f.Data, &r); err != nil {
		return nil, err
	}

	if r.Type == "" {
		r.Type = f.Name
	}

	if r.Type == responseItemAdded || (r.Type == responseItemDone && r.Item.Type != "") {
		switch r.Item.Type {
		case itemMessage, itemReason, itemCall, itemCustomCall:
		case itemSearchCall:
			if r.Item.CallID == "" {
				return d.skip(r.Item.Type)
			}
		default:
			return d.skip(r.Item.Type)
		}
	}

	switch r.Type {
	case "response.created":
		m, err := d.metadata(r.Response.ID, r.Response.Model, r.Response.Usage, false)
		return []Event{m}, err
	case "response.completed", responseIncomplete:
		_, err := d.metadata(r.Response.ID, r.Response.Model, r.Response.Usage, true)

		if err != nil {
			return nil, err
		}

		if r.Type == responseIncomplete {
			reason := r.Response.IncompleteDetails.Reason
			if reason == "" {
				reason = statusIncomplete
			}

			d.meta.FinishReason = decodeFinish(reason)
		}

		return []Event{d.terminal("")}, nil
	case evError, responseFailed:
		failure := r.Response.Error
		if failure.Message == "" {
			failure = r.Error
		}

		if failure.Message == "" {
			failure = wireError{Code: r.Code, Message: r.Message}
		}

		return []Event{d.failed(failure)}, nil
	default:
		return d.responseBlocks(r), nil
	}
}

func (d *streamDecoder) responseBlocks(r responseChunk) []Event {
	it := d.items[r.Index]
	hasArgs := it != nil && it.hasArgs
	var b Delta
	part := r.Part

	switch r.Type {
	case responseItemAdded:
		b = r.call()

		switch {
		case b.Kind == "":
			return nil
		case b.Tool.Type == toolCustom:
			// hasArgs must stay false until the input arrives.
			return []Event{d.block(d.part(r.Index, part), Delta{Kind: blockCall, ID: b.ID, Name: b.Name, Tool: b.Tool, Arguments: customOpen})}
		case b.Tool.Type == toolSearch || b.Arguments == "{}":
			b.Arguments = ""
		}
	case "response.custom_tool_call_input.delta":
		b = Delta{Kind: blockCall, Arguments: escapeString(r.Delta)}
	case "response.function_call_arguments.delta":
		b = Delta{Kind: blockCall, Arguments: r.Delta}
	case "response.function_call_arguments.done":
		if hasArgs || r.Arguments == "" {
			return nil
		}

		b = Delta{Kind: blockCall, Arguments: r.Arguments}
	case responseItemDone:
		return d.itemDone(r, hasArgs)
	case "response.output_text.delta":
		b = Delta{Kind: blockText, Text: r.Delta}
	case "response.refusal.delta":
		b = Delta{Kind: blockRefusal, Text: r.Delta}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		part = r.Summary
		b = Delta{Kind: blockThink, Text: r.Delta}
	default:
		return nil
	}

	index := d.part(r.Index, part)

	if b.Kind == blockCall && b.Arguments != "" {
		d.items[r.Index].hasArgs = true
	}

	return []Event{d.block(index, b)}
}

// itemDone emits what the deltas of a finished item did not carry, then ends its blocks.
func (d *streamDecoder) itemDone(r responseChunk, hasArgs bool) []Event {
	it := d.items[r.Index]

	var events []Event

	if r.Item.Type == itemReason && r.Item.Encrypted != "" {
		b := Delta{Kind: blockThink, Opaque: Opaque{Data: r.Item.Encrypted}}

		var index int

		if it != nil && len(it.parts) > 0 {
			parts := slices.Sorted(maps.Keys(it.parts))
			index = it.parts[parts[0]]
		} else {
			index = d.part(r.Index, r.Summary)
		}

		events = append(events, d.block(index, b))
		it = d.items[r.Index]
	}

	b := r.call()
	emit := b.Kind != "" && !hasArgs && (it == nil || b.Arguments != "")

	if b.Tool.Type == toolCustom {
		emit = true

		switch {
		case it == nil:
			b.Arguments = customArguments(r.Item.Input)
		case hasArgs:
			b.Arguments = customClose
		default:
			b.Arguments = escapeString(r.Item.Input) + customClose
		}
	}

	if emit {
		events = append(events, d.block(d.part(r.Index, 0), b))
		it = d.items[r.Index]
	}

	if it != nil {
		for _, index := range slices.Sorted(maps.Values(it.parts)) {
			events = append(events, Event{Kind: evBlockEnd, Index: index})
		}

		delete(d.items, r.Index)
	}

	return events
}
