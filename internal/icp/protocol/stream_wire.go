package protocol

// These frames repeat for every token, where building a map costs most of the encoding. The
// fields are in alphabetical order, like the keys of the frames that are built as maps.

type chatChunk struct {
	Choices [1]chatChoice `json:"choices"`
	Created int64         `json:"created"`
	ID      string        `json:"id"`
	Model   string        `json:"model"`
	Object  string        `json:"object"`
}

type chatChoice struct {
	Delta  chatChunkDelta `json:"delta"`
	Finish *string        `json:"finish_reason"`
	Index  int            `json:"index"`
}

type chatChunkDelta struct {
	Content   *string        `json:"content,omitempty"`
	Reasoning string         `json:"reasoning_content,omitempty"`
	Refusal   *string        `json:"refusal,omitempty"`
	Role      string         `json:"role,omitempty"`
	Calls     []chatToolCall `json:"tool_calls,omitempty"`
}

type chatToolCall struct {
	Custom   *chatCallText `json:"custom,omitempty"`
	Function *chatCallText `json:"function,omitempty"`
	ID       *string       `json:"id,omitempty"`
	Index    int           `json:"index"`
	Type     string        `json:"type,omitempty"`
}

type chatCallText struct {
	Arguments *string `json:"arguments,omitempty"`
	Input     *string `json:"input,omitempty"`
	Name      *string `json:"name,omitempty"`
}

type anthropicDelta struct {
	Delta struct {
		PartialJSON string `json:"partial_json,omitempty"`
		Text        string `json:"text,omitempty"`
		Thinking    string `json:"thinking,omitempty"`
		Type        string `json:"type"`
	} `json:"delta"`
	Index int    `json:"index"`
	Type  string `json:"type"`
}

type responsesDelta struct {
	ContentIndex *int   `json:"content_index,omitempty"`
	Delta        string `json:"delta"`
	ItemID       string `json:"item_id"`
	OutputIndex  int    `json:"output_index"`
	Sequence     int    `json:"sequence_number"`
	SummaryIndex *int   `json:"summary_index,omitempty"`
	Type         string `json:"type"`
}
