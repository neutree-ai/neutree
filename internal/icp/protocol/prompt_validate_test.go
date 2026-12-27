package protocol

import (
	"errors"
	"testing"
)

func TestPromptBytesCountsTextFields(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want int64
	}{
		{
			name: "nested text fields",
			body: `{"system":"sys","instructions":{"text":"instruction","thinking":"think"},"messages":[{"content":"message","output":"out","arguments":"args","tool_calls":[{"function":{"text":"fn"}}]}],"input":[{"content":[{"text":"input"}]}],"prompt":{"function":{"arguments":"prompt"}}}`,
			want: 46,
		},
		{
			name: "escaped strings use decoded byte length",
			body: `{"instructions":"\u4f60\u597d","messages":[{"content":[{"text":"é"}]}]}`,
			want: 8,
		},
		{
			name: "image fields are ignored",
			body: `{"messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA","source":{"data":"ignored"}}},{"type":"text","text":"ok"}],"source":{"data":"ignored"},"url":"ignored"}]}`,
			want: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := Inspect([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}

			if got := e.PromptBytes(); got != tc.want {
				t.Fatalf("PromptBytes() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestValidateRequestAnthropicBase64Images(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		valid  bool
	}{
		{name: "valid", source: `{"type":"base64","media_type":"image/png","data":"YWJj"}`, valid: true},
		{name: "media type is not an image", source: `{"type":"base64","media_type":"application/pdf","data":"YWJj"}`},
		{name: "media type contains comma", source: `{"type":"base64","media_type":"image/png,evil","data":"YWJj"}`},
		{name: "empty data", source: `{"type":"base64","media_type":"image/png","data":""}`},
		{name: "null data", source: `{"type":"base64","media_type":"image/png","data":null}`},
		{name: "number data", source: `{"type":"base64","media_type":"image/png","data":1}`},
		{name: "object data", source: `{"type":"base64","media_type":"image/png","data":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"messages":[{"role":"user","content":[{"type":"image","source":` + tc.source + `}]}]}`
			e, err := Inspect([]byte(body))
			if err != nil {
				t.Fatal(err)
			}

			err = ValidateRequest(AnthropicMessages, e)
			if tc.valid && err != nil {
				t.Fatal(err)
			}
			if !tc.valid && err == nil {
				t.Fatal("ValidateRequest accepted invalid base64 image")
			}
		})
	}
}

func TestValidateRequestImageAndFileReferences(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wire    ID
		body    string
		feature string
	}{
		{
			name: "chat data image",
			wire: OpenAIChat,
			body: `{"messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,YWJj"}}]}]}`,
		},
		{
			name:    "chat file image rejected",
			wire:    OpenAIChat,
			body:    `{"messages":[{"content":[{"type":"image_url","image_url":{"url":"file:///tmp/image.png"}}]}]}`,
			feature: "image",
		},
		{
			name:    "chat file reference rejected",
			wire:    OpenAIChat,
			body:    `{"messages":[{"content":[{"type":"file","file":{"file_id":"f"}}]}]}`,
			feature: "file.file_id",
		},
		{
			name:    "responses file reference rejected",
			wire:    OpenAIResponses,
			body:    `{"input":[{"content":[{"type":"input_image","file_id":"f"}]}]}`,
			feature: "file_id",
		},
		{
			name:    "anthropic nested file reference rejected",
			wire:    AnthropicMessages,
			body:    `{"messages":[{"content":[{"type":"tool_result","content":[{"type":"document","source":{"type":"file","file_id":"f"}}]}]}]}`,
			feature: "source.file_id",
		},
		{
			name:    "responses item reference rejected",
			wire:    OpenAIResponses,
			body:    `{"input":[{"type":"item_reference","id":"item"}]}`,
			feature: "item_reference",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, err := Inspect([]byte(tc.body))
			if err != nil {
				t.Fatal(err)
			}

			err = ValidateRequest(tc.wire, e)
			if tc.feature == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}

			var unsupported *UnsupportedError
			if tc.feature == "image" {
				if err == nil {
					t.Fatal("ValidateRequest accepted file image URL")
				}
				return
			}
			if !errors.As(err, &unsupported) || unsupported.Feature != tc.feature {
				t.Fatalf("ValidateRequest() error = %v, want feature %q", err, tc.feature)
			}
		})
	}
}
