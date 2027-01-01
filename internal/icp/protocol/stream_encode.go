package protocol

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

type streamBlock struct {
	kind, callID, name, status string
	opaque                     Opaque
	position, toolIndex        int
	text                       strings.Builder // final Responses items and pending parallel Anthropic calls
	closed, hasArgs            bool
	tool                       ToolRef
	input                      customInput
}

func (b *streamBlock) itemKind() string {
	switch b.tool.Type {
	case toolCustom:
		return itemCustomCall
	case toolSearch:
		return itemSearchCall
	default:
		return b.kind
	}
}

type streamEncoder struct {
	wire              ID
	opts              EncodeOpts
	id, model, finish string
	usage             *Usage
	seq, tools        int
	created           int64
	started           bool
	blocks            map[int]*streamBlock
	order             []*streamBlock
	anthActive        int
	finishing         bool
	incomplete        bool
}

func (c wireCodec) NewStreamEncoder(opts EncodeOpts) StreamEncoder {
	return &streamEncoder{wire: ID(c), opts: opts, id: opts.ID, model: opts.Model, created: opts.Created, blocks: make(map[int]*streamBlock)}
}

// A semantic event can expand to several wire frames. Stop writing on the first client error.
type frameWriter struct {
	*streamEncoder
	emit func(Frame) error
	err  error
}

func (w *frameWriter) send(name string, body wireObject) {
	w.sendDelta(name, body, 0)
}

func (w *frameWriter) sendDelta(name string, body wireObject, generated int) {
	if w.err != nil {
		return
	}

	if name != "" {
		body["type"] = name
	}

	if w.wire == OpenAIResponses {
		body["sequence_number"] = w.seq
		w.seq++
	}

	data, err := json.Marshal(body)
	if err != nil {
		w.err = err
		return
	}

	var raw []byte
	if name != "" {
		raw = []byte("event: " + name + "\n")
	}

	raw = append(raw, "data: "...)
	raw = append(raw, data...)
	raw = append(raw, '\n', '\n')
	w.err = w.emit(Frame{Name: name, HasData: true, Data: data, Raw: raw, GeneratedBytes: generated})
}

func (e *streamEncoder) Push(ev Event, emit func(Frame) error) error {
	if !e.started && e.id == "" {
		e.id = ev.ID
	}

	if !e.started && e.model == "" {
		e.model = ev.Model
	}

	if ev.Usage != nil {
		e.usage = ev.Usage
	}

	if ev.FinishReason != "" {
		e.finish = ev.FinishReason
	}

	if ev.Kind == evError {
		code := cmp.Or(ev.ErrCode, upstreamError)
		if code == overloadedError && e.wire != AnthropicMessages {
			code = upstreamError // only Messages defines this type
		}

		return emit(Frame{Raw: ErrorFrameWithCode(e.wire, e.seq, code, ev.Err)})
	}

	w := frameWriter{streamEncoder: e, emit: emit}

	if !e.started {
		e.started = true
		switch e.wire {
		case OpenAIChat:
			w.chat(wireObject{"role": roleAssistant}, nil, 0)
		case AnthropicMessages:
			msg := wireObject{"type": itemMessage, "role": roleAssistant, "id": e.id, "model": e.model,
				"content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": e.anthUsage()}
			w.send("message_start", wireObject{itemMessage: msg})
		case OpenAIResponses:
			w.send("response.created", wireObject{"response": e.response("in_progress")})
		}
	}

	switch ev.Kind {
	case evBlock:
		w.chunk(ev)
	case evBlockEnd:
		if b := e.blocks[ev.Index]; b != nil && !b.closed {
			w.closeBlock(b)
		}
	case evEnd:
		w.finishStream()
	}

	return w.err
}

func (e *streamEncoder) anthUsage() wireObject {
	if e.usage == nil {
		return wireObject{"input_tokens": 0, "output_tokens": 0}
	}

	return renderUsage(AnthropicMessages, e.usage)
}

func (w *frameWriter) chat(delta wireObject, finish any, generated int) {
	w.sendDelta("", wireObject{"object": "chat.completion.chunk", "id": w.id, "created": w.created, "model": w.model,
		"choices": []any{wireObject{"index": 0, "delta": delta, "finish_reason": finish}}}, generated)
}

func (w *frameWriter) chunk(ev Event) {
	d := ev.Delta
	sig, sameWire := d.Opaque.For(w.wire)

	if (d.Kind == blockRedacted && w.wire != AnthropicMessages) ||
		(d.Kind == blockThink && d.Text == "" && d.Opaque.Data != "" && !sameWire) {
		return
	}

	b := w.blocks[ev.Index]

	first := b == nil
	if first {
		if w.wire == AnthropicMessages && w.anthActive < len(w.order) && w.order[w.anthActive].kind != blockCall {
			w.closeBlock(w.order[w.anthActive])
		}

		b = &streamBlock{kind: d.Kind, callID: d.ID, name: d.Name, position: len(w.order), toolIndex: w.tools}

		if d.Kind == blockCall {
			w.tools++

			b.tool = toolRef(w.opts.Tools, d.Tool, d.Name)
		}

		w.blocks[ev.Index] = b
		w.order = append(w.order, b)
	}

	if b.closed {
		w.err = fmt.Errorf("delta after close for block %d", ev.Index)
		return
	}

	delta := d.Text
	if b.kind == blockCall {
		delta = d.Arguments
		b.hasArgs = b.hasArgs || delta != ""

		if b.tool.Type == toolCustom {
			delta = b.input.push(delta)
		}
	}

	if sig != "" {
		b.opaque.Wire = w.wire
		b.opaque.Data += sig
	}

	switch w.wire {
	case OpenAIChat:
		w.chatDelta(b, first, delta, len(delta))
	case OpenAIResponses:
		if first {
			w.responseOpen(b)
		}

		if delta != "" {
			w.responseText(b, delta, len(delta))
		}
	case AnthropicMessages:
		// Chat can interleave parallel tool calls. Anthropic requires sequential blocks;
		// keep only the later calls pending while forwarding the first call incrementally.
		if w.anthActive == b.position {
			if first {
				w.anthOpen(b)
			}

			w.anthDelta(b, delta, sig)
		} else {
			b.text.WriteString(delta)
		}
	}
}

func (w *frameWriter) chatDelta(b *streamBlock, first bool, delta string, generated int) {
	switch b.kind {
	case blockCall:
		kind, fn := typeFunction, wireObject{"arguments": delta}

		if b.tool.Type == toolCustom {
			if !first && delta == "" {
				return
			}

			kind, fn = toolCustom, wireObject{"input": delta}
		}

		call := wireObject{"index": b.toolIndex, kind: fn}
		if first {
			call["type"] = kind
			call["id"] = b.callID
			fn["name"] = b.name
		}

		w.chat(wireObject{finishTools: []any{call}}, nil, generated)
	case blockThink:
		if delta != "" {
			w.chat(wireObject{"reasoning_content": delta}, nil, generated)
		}
	case blockRefusal:
		w.chat(wireObject{blockRefusal: delta}, nil, generated)
	case blockText:
		w.chat(wireObject{"content": delta}, nil, generated)
	}
}

func (w *frameWriter) anthOpen(b *streamBlock) {
	var cb wireObject

	switch b.kind {
	case blockThink:
		cb = wireObject{"type": blockThink, blockThink: ""}
	case blockRedacted:
		cb = wireObject{"type": b.kind, "data": b.opaque.Data}
	case blockCall:
		cb = wireObject{"type": b.kind, "id": b.callID, "name": b.name, "input": wireObject{}}
	default:
		cb = wireObject{"type": blockText, blockText: ""}
	}

	w.send("content_block_start", wireObject{"index": b.position, "content_block": cb})
}
func (w *frameWriter) anthDelta(b *streamBlock, delta, signature string) {
	if delta != "" {
		kind, key := "text_delta", blockText
		switch b.kind {
		case blockThink:
			kind, key = "thinking_delta", blockThink
		case blockCall:
			kind, key = "input_json_delta", "partial_json"
		}

		w.sendDelta("content_block_delta", wireObject{"index": b.position, "delta": wireObject{"type": kind, key: delta}}, len(delta))
	}

	if b.kind == blockThink && signature != "" {
		w.send("content_block_delta", wireObject{"index": b.position, "delta": wireObject{"type": "signature_delta", "signature": signature}})
	}
}

func (w *frameWriter) closeBlock(b *streamBlock) {
	b.closed = true

	if b.kind == blockCall {
		rest := ""
		if b.tool.Type == toolCustom {
			rest = b.input.close()
		} else if !b.hasArgs {
			rest = "{}"
		}

		if rest != "" {
			switch w.wire {
			case OpenAIChat:
				w.chatDelta(b, false, rest, 0)
			case OpenAIResponses:
				w.responseText(b, rest, 0)
			}
		}
	}

	switch w.wire {
	case AnthropicMessages:
		if b.position != w.anthActive {
			return
		}

		w.send("content_block_stop", wireObject{"index": b.position})

		w.anthActive++
		for w.anthActive < len(w.order) {
			next := w.order[w.anthActive]
			w.anthOpen(next)
			nextSig, _ := next.opaque.For(AnthropicMessages)
			w.anthDelta(next, next.text.String(), nextSig)
			next.text.Reset()

			if !next.closed {
				break
			}

			w.send("content_block_stop", wireObject{"index": next.position})

			w.anthActive++
		}
	case OpenAIResponses:
		if b.status == "" {
			b.status = statusComplete
			if w.finishing && w.incomplete {
				b.status = statusIncomplete
			}
		}

		w.responseClose(b)
	}
}

func (w *frameWriter) finishStream() {
	if w.wire == AnthropicMessages && len(w.order) == 0 {
		w.chunk(Event{Delta: Delta{Kind: blockText}})
	}

	reason := encodeFinish(w.wire, w.finish)
	w.finishing = true
	w.incomplete = w.wire == OpenAIResponses && reason == statusIncomplete

	for _, b := range w.order {
		if !b.closed {
			w.closeBlock(b)
		}
	}

	w.finishing = false

	if w.err != nil {
		return
	}

	switch w.wire {
	case AnthropicMessages:
		if (w.finish == "" || w.finish == finishStop) && slices.ContainsFunc(w.order, func(b *streamBlock) bool { return b.kind == blockRefusal }) {
			reason = blockRefusal
		}

		w.send("message_delta", wireObject{"delta": wireObject{"stop_reason": reason, "stop_sequence": nil}, "usage": w.anthUsage()})
		w.send("message_stop", wireObject{})
	case OpenAIResponses:
		w.send("response."+reason, wireObject{"response": w.response(reason)})
	case OpenAIChat:
		w.chat(wireObject{}, reason, 0)

		if w.opts.IncludeUsage && w.usage != nil {
			w.send("", wireObject{"object": "chat.completion.chunk", "id": w.id, "created": w.created, "model": w.model,
				"choices": []any{}, "usage": renderUsage(w.wire, w.usage)})
		}

		if w.err == nil {
			w.err = w.emit(Frame{HasData: true, Data: []byte(chatDone), Raw: []byte("data: [DONE]\n\n")})
		}
	}
}
