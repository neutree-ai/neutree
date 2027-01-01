package protocol

func Codecs() map[ID]Codec {
	return map[ID]Codec{
		OpenAIChat: wireCodec(OpenAIChat), AnthropicMessages: wireCodec(AnthropicMessages), OpenAIResponses: wireCodec(OpenAIResponses),
	}
}

// Strict returns a codec that fails on response content it cannot show to a policy.
// A same-protocol relay needs it, because the client can receive the upstream's original bytes.
func Strict(c Codec) Codec {
	if w, ok := c.(wireCodec); ok {
		return strictCodec{w}
	}

	return c
}

type strictCodec struct{ wireCodec }

func (c strictCodec) DecodeResponse(raw []byte) (Response, error) {
	var dropped Dropped

	r, err := c.decodeResponse(raw, &dropped)
	if len(dropped) > 0 {
		return r, &UnsupportedError{dropped[0]}
	}

	for _, b := range r.Blocks {
		if b.Kind == blockImage {
			return r, &UnsupportedError{b.Kind}
		}
	}

	return r, err
}

func (c strictCodec) NewStreamDecoder() StreamDecoder {
	d := newDecoder(ID(c.wireCodec))
	d.strict = true

	return d
}
