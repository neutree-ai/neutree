package protocol

import "maps"

func (e *streamEncoder) response(status string) wireObject {
	output := make([]wireObject, 0, len(e.order))
	for _, b := range e.order {
		output = append(output, e.responseItem(b, true))
	}

	r := wireObject{"object": "response", "id": e.id, "model": e.model, "created_at": e.created, "status": status, "output": output,
		"error": nil, "incomplete_details": nil, "usage": renderUsage(OpenAIResponses, e.usage)}
	if status == statusIncomplete {
		r["incomplete_details"] = wireObject{"reason": responsesIncompleteReason(e.finish)}
	}

	return r
}

func responsePart(b *streamBlock) wireObject {
	switch b.kind {
	case blockThink:
		return wireObject{"type": "summary_text", blockText: b.text.String()}
	case blockRefusal:
		return wireObject{"type": blockRefusal, blockRefusal: b.text.String()}
	default:
		return wireObject{"type": "output_text", blockText: b.text.String(), "annotations": []any{}}
	}
}

func (e *streamEncoder) responseItem(b *streamBlock, complete bool) wireObject {
	status := b.status
	if status == "" {
		status = "in_progress"
	}

	item := wireObject{"id": itemID(b.itemKind(), e.id, b.position), "status": status}
	var parts []wireObject

	if complete {
		if b.status == "" {
			item["status"] = statusComplete
		}

		parts = []wireObject{responsePart(b)}
	} else {
		parts = []wireObject{}
	}

	switch b.kind {
	case blockCall:
		maps.Copy(item, responsesCallItem(b.tool, b.name, b.callID, b.text.String()))
	case blockThink:
		item["type"] = itemReason
		item["summary"] = parts

		if enc, ok := b.opaque.For(OpenAIResponses); ok {
			item["encrypted_content"] = enc
		}
	default:
		item["type"] = itemMessage
		item["role"] = roleAssistant
		item["content"] = parts
	}

	return item
}

func (e *streamEncoder) coords(b *streamBlock) wireObject {
	a := wireObject{"output_index": b.position, "item_id": itemID(b.itemKind(), e.id, b.position)}

	switch b.kind {
	case blockThink:
		a["summary_index"] = 0
	case blockText, blockRefusal:
		a["content_index"] = 0
	}

	return a
}

func (w *frameWriter) responseOpen(b *streamBlock) {
	w.send(responseItemAdded, wireObject{"output_index": b.position, "item": w.responseItem(b, false)})

	if b.kind == blockCall {
		return
	}

	args := w.coords(b)
	args["part"] = responsePart(b)

	if b.kind == blockThink {
		w.send("response.reasoning_summary_part.added", args)
	} else {
		w.send("response.content_part.added", args)
	}
}

func responseDeltaName(kind string) string {
	switch kind {
	case itemCustomCall:
		return "response.custom_tool_call_input"
	case blockCall:
		return "response.function_call_arguments"
	case blockThink:
		return "response.reasoning_summary_text"
	case blockRefusal:
		return "response.refusal"
	default:
		return "response.output_text"
	}
}

func (w *frameWriter) responseText(b *streamBlock, delta string, generated int) {
	b.text.WriteString(delta)

	// Responses has no argument events for a tool search.
	if b.tool.Type == toolSearch {
		return
	}

	name := responseDeltaName(b.itemKind()) + ".delta"
	frame := responsesDelta{Type: name, Sequence: w.nextSequence(), Delta: delta, OutputIndex: b.position, ItemID: itemID(b.itemKind(), w.id, b.position)}

	switch b.kind {
	case blockThink:
		frame.SummaryIndex = new(int)
	case blockText, blockRefusal:
		frame.ContentIndex = new(int)
	}

	w.write(name, &frame, generated)
}

func (w *frameWriter) responseClose(b *streamBlock) {
	args := w.coords(b)

	switch b.itemKind() {
	case itemCustomCall:
		args["input"] = b.text.String()
	case blockCall:
		args["arguments"] = b.text.String()
		args["name"] = b.name
	case blockRefusal:
		args[blockRefusal] = b.text.String()
	default:
		args[blockText] = b.text.String()
	}

	if b.tool.Type != toolSearch {
		w.send(responseDeltaName(b.itemKind())+".done", args)
	}

	if b.kind != blockCall {
		args = w.coords(b)
		args["part"] = responsePart(b)

		if b.kind == blockThink {
			w.send("response.reasoning_summary_part.done", args)
		} else {
			w.send("response.content_part.done", args)
		}
	}

	w.send(responseItemDone, wireObject{"output_index": b.position, "item": w.responseItem(b, true)})
}
