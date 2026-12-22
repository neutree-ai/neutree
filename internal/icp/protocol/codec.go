package protocol

import "encoding/json"

type Block struct {
	Kind, Text, ID, Name string
	Data                 json.RawMessage
	Image                Image
	Opaque               Opaque
	Content              []Block // tool result content, including images
	IsError              bool
}

type Image struct {
	URL, MediaType, Data, Detail string
}

func (i Image) DataURL() string {
	if i.Data == "" {
		return i.URL
	}

	return "data:" + i.MediaType + ";base64," + i.Data
}

type Opaque struct {
	Wire ID
	Data string
}

func (o Opaque) For(wire ID) (string, bool) {
	return o.Data, o.Wire == wire && o.Data != ""
}

type Message struct {
	Role   string
	Blocks []Block
}

type OutputFormat struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type Request struct {
	OutputFormat OutputFormat
	Reasoning    Reasoning
	Model        string
	Stream       bool
	Messages     []Message
	Tools        []Tool
	ToolChoice   string
	ToolName     string
	Parallel     *bool
	Params       map[string]json.RawMessage // canonical keys: temperature, top_p, max_tokens, stop
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type EncodeOpts struct {
	Created      int64
	ID, Model    string
	IncludeUsage bool
	Defaults     map[string]json.RawMessage
}

type wireCodec ID
