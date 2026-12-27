package protocol

func Codecs() map[ID]Codec {
	return map[ID]Codec{
		OpenAIChat: wireCodec(OpenAIChat), AnthropicMessages: wireCodec(AnthropicMessages), OpenAIResponses: wireCodec(OpenAIResponses),
	}
}
