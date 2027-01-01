// Package icp_test checks that the cost of a request stays proportional to its size.
//
// Each row of requestCases, streamCases and responseCases is one dimension that a client or an
// upstream controls. The test sends it through the whole gateway, for each protocol pair, at two
// sizes. Add a row when the gateway starts to read a new field.
//
// Allocations are exact, so they find copies of earlier data at small sizes. Repeated scans or moves
// of a list show only in CPU time, and some only above 1 MB. Run those sizes by hand after a change
// to a loop over client data. It takes several minutes for all rows:
//
//	ICP_SCALING_SIZE=1048576 go test -timeout 30m -run TestCostFollowsSize ./internal/icp
package icp_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/protocol"
	"github.com/neutree-ai/neutree/internal/icp/proxy"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	chat      = protocol.OpenAIChat
	messages  = protocol.AnthropicMessages
	responses = protocol.OpenAIResponses
)

var wires = []protocol.ID{chat, messages, responses}

// scalingCase names the protocol of a body and makes one of about size bytes.
type scalingCase struct {
	name string
	wire protocol.ID
	body func(size int) string
}

const (
	sizeStep      = 8
	smallSize     = 16 << 10
	maxDenseSize  = 256 << 10
	maxGrowth     = 2.5 // of the cost per byte between the two sizes, 1 is linear and sizeStep is quadratic
	maxCPUGrowth  = 3   // wider, because caches and the garbage collector change the time
	largeGrowth   = 2   // of the CPU time from largeSize on, where this noise is small
	largeSize     = 1 << 20
	maxAllocation = 300 // allocated bytes for a byte of input, for the smallest useful items
)

// denseAllocation has the rows with items of a few bytes. Each one still takes a whole Go struct.
var denseAllocation = map[string]float64{
	"empty parts": 750, "scalar parts": 1300, "empty tools": 600, "scalar tools": 1100, "empty calls": 1100,
	"calls in one frame": 1500, "empty calls in one frame": 1000, "thinking and text": 1300,
}

// policyGrowth has the rows where a policy adds a known copy for each output window or delta: the
// approved text of one large delta, up to the buffer limit of the policy, and a split signature.
var policyGrowth = map[string]float64{"large delta": 4, "signature": sizeStep}

// fill joins items until they reach size.
func fill(size int, item func(i int) string) string {
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(item(i))
	}
	return b.String()
}

func same(s string) func(int) string { return func(int) string { return s } }

func numbered(format string) func(int) string {
	return func(i int) string { return strings.ReplaceAll(format, "#", fmt.Sprint(i)) }
}

// list makes a body where format has the filled list in place of @.
func list(format string, item func(int) string) func(int) string {
	return func(size int) string { return strings.Replace(format, "@", fill(size, item), 1) }
}

// long makes a body where format has one string of about size bytes in place of @.
func long(format, unit string) func(int) string {
	return func(size int) string { return strings.Replace(format, "@", strings.Repeat(unit, size/len(unit)), 1) }
}

func nested(format, open, inner, end string, maxDepth int) func(int) string {
	return func(size int) string {
		n := min(maxDepth, size/(len(open)+len(end)))
		return strings.Replace(format, "@", strings.Repeat(open, n)+inner+strings.Repeat(end, n), 1)
	}
}

const (
	hi        = `{"role":"user","content":"hi"}`
	chatMsgs  = `{"model":"m","messages":[@]}`
	chatParts = `{"model":"m","messages":[{"role":"user","content":[@]}]}`
	chatTools = `{"model":"m","messages":[` + hi + `],"tools":[@]}`
	anthMsgs  = `{"model":"m","max_tokens":9,"messages":[@]}`
	anthParts = `{"model":"m","max_tokens":9,"messages":[{"role":"user","content":[@]}]}`
	anthAsst  = `{"model":"m","max_tokens":9,"messages":[{"role":"assistant","content":[@]}]}`
	anthTools = `{"model":"m","max_tokens":9,"messages":[` + hi + `],"tools":[@]}`
	respItems = `{"model":"m","input":[@]}`
	respParts = `{"model":"m","input":[{"role":"user","content":[@]}]}`
	respTools = `{"model":"m","input":"hi","tools":[@]}`
)

// half makes a body with two lists that both grow with the size.
func half(format string, first, second func(int) string) func(int) string {
	return func(size int) string {
		return strings.Replace(strings.Replace(format, "@", fill(size/2, first), 1), "@", fill(size/2, second), 1)
	}
}

var (
	name256 = strings.Repeat("é", 128)
	text200 = strings.Repeat("a", 200)
)

var requestCases = []scalingCase{
	{"messages", chat, list(chatMsgs, same(hi))},
	{"empty messages", chat, list(chatMsgs, same(`{"role":"user"}`))},
	{"alternating", chat, list(chatMsgs, same(`{"role":"user","content":"a"},{"role":"assistant","content":"b"}`))},
	{"parts", chat, list(chatParts, same(`{"type":"text","text":"a"}`))},
	{"empty parts", chat, list(chatParts, same(`{}`))},
	{"scalar parts", chat, list(chatParts, same(`0`))},
	{"unknown parts", chat, list(chatParts, numbered(`{"type":"x#","text":1}`))},
	{"images", chat, list(chatParts, same(`{"type":"image_url","image_url":{"url":"https://a/b"}}`))},
	{"invalid images", chat, list(chatParts, same(`{"type":"image_url","image_url":{"url":"x"}}`))},
	{"large image", chat, long(`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,@"}}]}]}`, "AAAA")},
	{"system messages", chat, list(chatMsgs, same(`{"role":"system","content":"a"}`))},
	{"later system messages", chat, list(`{"model":"m","messages":[`+hi+`,@]}`, same(`{"role":"system","content":"a"}`))},
	{"reasoning messages", chat, list(chatMsgs, same(`{"role":"assistant","reasoning":"r","content":"a"}`))},
	{"calls", chat, list(`{"model":"m","messages":[{"role":"assistant","tool_calls":[@]}]}`, numbered(`{"id":"#","function":{"name":"f","arguments":"{}"}}`))},
	{"empty calls", chat, list(`{"model":"m","messages":[{"role":"assistant","tool_calls":[@]}]}`, same(`{}`))},
	{"malformed arguments", chat, list(`{"model":"m","messages":[{"role":"assistant","tool_calls":[@]}]}`, numbered(`{"id":"#","function":{"name":"f","arguments":"{\"a"}}`))},
	{"large malformed arguments", chat, long(`{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"1","function":{"name":"f","arguments":"@"}}]}]}`, `{\"`)},
	{"large arguments", chat, func(size int) string {
		args, _ := json.Marshal(`{"a":[` + fill(size, same("0")) + `]}`)
		return `{"model":"m","messages":[{"role":"assistant","tool_calls":[{"id":"1","function":{"name":"f","arguments":` + string(args) + `}}]}]}`
	}},
	{"custom calls", chat, list(`{"model":"m","messages":[{"role":"assistant","tool_calls":[@]}]}`, numbered(`{"id":"#","type":"custom","custom":{"name":"f","input":"a\n\u0001"}}`))},
	{"unknown calls and results", chat, half(`{"model":"m","messages":[{"role":"assistant","tool_calls":[@]},@]}`, numbered(`{"id":"#","type":"x#"}`), numbered(`{"role":"tool","tool_call_id":"#","content":"a"}`))},
	{"calls then results", chat, half(`{"model":"m","messages":[{"role":"assistant","tool_calls":[@]},@]}`, numbered(`{"id":"#","function":{"name":"f"}}`), numbered(`{"role":"tool","tool_call_id":"#","content":"a"}`))},
	{"held system messages", chat, half(`{"model":"m","messages":[{"role":"assistant","tool_calls":[@]},@]}`, numbered(`{"id":"#","function":{"name":"f"}}`), same(`{"role":"system","content":"a"}`))},
	{"calls then single calls", chat, half(`{"model":"m","messages":[{"role":"assistant","tool_calls":[@]},@]}`, numbered(`{"id":"#","function":{"name":"f"}}`), numbered(`{"role":"assistant","tool_calls":[{"id":"x#","function":{"name":"f"}}]}`))},
	{"result images", chat, list(chatMsgs, numbered(`{"role":"tool","tool_call_id":"#","content":[{"type":"image_url","image_url":"https://a/b"}]}`))},
	{"tools", chat, list(chatTools, numbered(`{"type":"function","function":{"name":"f#"}}`))},
	{"duplicate tools", chat, list(chatTools, same(`{"type":"function","function":{"name":"f"}}`))},
	{"empty tools", chat, list(chatTools, same(`{}`))},
	{"scalar tools", chat, list(chatTools, same(`0`))},
	{"custom tools", chat, list(chatTools, numbered(`{"type":"custom","custom":{"name":"f#"}}`))},
	{"allowed tools", chat, half(`{"model":"m","messages":[`+hi+`],"tools":[@],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[@]}}}`, numbered(`{"type":"function","function":{"name":"f#"}}`), numbered(`{"type":"function","function":{"name":"f#"}}`))},
	{"empty allowed tools", chat, list(`{"model":"m","messages":[`+hi+`],"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[@]}}}`, same(`{}`))},
	{"unknown fields", chat, list(`{"model":"m","messages":[`+hi+`],@}`, numbered(`"x#":1`))},
	{"long unknown fields", chat, list(`{"model":"m","messages":[`+hi+`],@}`, numbered(`"`+strings.Repeat("x", 1000)+`#":1`))},
	{"stop", chat, list(`{"model":"m","messages":[`+hi+`],"stop":[@]}`, same(`"a"`))},
	{"include", responses, list(`{"model":"m","input":"hi","include":[@]}`, numbered(`"x#"`))},
	{"schema", chat, list(`{"model":"m","messages":[`+hi+`],"response_format":{"type":"json_schema","json_schema":{"name":"s","description":"d","schema":{"type":"object","properties":{@}}}}}`, numbered(`"p#":{"type":"string"}`))},
	{"deep unknown content", chat, nested(`{"model":"m","messages":[{"role":"user","content":"hi","output":@}]}`, "[", "0", "]", 9000)},
	{"deep text", chat, nested(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"a","content":@}]}]}`, `{"content":`, "0", "}", 9000)},
	{"escapes", chat, long(`{"model":"m","messages":[{"role":"user","content":"@"}]}`, `\u0001<\"`)},
	{"long text", chat, long(`{"model":"m","messages":[{"role":"user","content":"@"}]}`, "a")},

	{"messages", messages, list(anthMsgs, same(hi))},
	{"alternating", messages, list(anthMsgs, same(`{"role":"user","content":"a"},{"role":"assistant","content":"b"}`))},
	{"aliases", messages, list(anthMsgs, same(`{"role":"ctx","content":"a"}`))},
	{"system parts", messages, list(`{"model":"m","max_tokens":9,"system":[@],"messages":[`+hi+`]}`, same(`{"type":"text","text":"a"}`))},
	{"later system messages", messages, list(`{"model":"m","max_tokens":9,"messages":[`+hi+`,@]}`, same(`{"role":"system","content":"a"}`))},
	{"parts", messages, list(anthParts, same(`{"type":"text","text":"a"}`))},
	{"unknown parts", messages, list(anthParts, numbered(`{"type":"x#","text":1}`))},
	{"images", messages, list(anthParts, same(`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AAAA"}}`))},
	{"large image", messages, long(`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"@"}}]}]}`, "AAAA")},
	{"thinking", messages, list(anthAsst, same(`{"type":"thinking","thinking":"a"}`))},
	{"signed thinking", messages, list(anthAsst, same(`{"type":"thinking","thinking":"a","signature":"s"}`))},
	{"redacted thinking", messages, list(anthAsst, same(`{"type":"redacted_thinking","data":"s"}`))},
	{"calls", messages, list(anthAsst, numbered(`{"type":"tool_use","id":"#","name":"f","input":{}}`))},
	{"large call", messages, list(`{"model":"m","max_tokens":9,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"f","input":{"a":[@]}}]}]}`, same(" 0"))},
	{"call turns", messages, list(anthMsgs, numbered(`{"role":"assistant","content":[{"type":"tool_use","id":"#","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"#","content":"a"}]}`))},
	{"results", messages, list(anthParts, numbered(`{"type":"tool_result","tool_use_id":"#","is_error":true,"content":"a"}`))},
	{"result parts", messages, list(`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":[@]}]}]}`, same(`{"type":"text","text":"a"}`))},
	{"tool references", messages, list(`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":[@]}]}]}`, numbered(`{"type":"tool_reference","tool_name":"f#"}`))},
	{"search results", messages, list(anthParts, same(`{"type":"search_result","title":"t","source":"s","content":[{"type":"text","text":"a"}]}`))},
	{"search result parts", messages, list(`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":[{"type":"search_result","title":"t","source":"s","content":[@]}]}]}`, same(`{"type":"text","text":"a"}`))},
	{"nested search results", messages, nested(anthParts, `{"type":"search_result","title":"t","content":[`, `{"type":"text","text":"a"}`, `]}`, 4900)},
	{"tools", messages, list(anthTools, numbered(`{"name":"f#","input_schema":{"type":"object"}}`))},
	{"unknown tools", messages, list(anthTools, numbered(`{"type":"x#","name":"f#"}`))},
	{"unknown fields", messages, list(`{"model":"m","max_tokens":9,"messages":[`+hi+`],"output_config":{@}}`, numbered(`"x#":1`))},
	{"deep unknown content", messages, nested(`{"model":"m","max_tokens":9,"messages":[{"role":"user","content":"hi","output":@}]}`, "[", "0", "]", 9000)},

	{"items", responses, list(respItems, same(hi))},
	{"empty items", responses, list(respItems, same(`{"type":"message","role":"user"}`))},
	{"unknown items", responses, list(respItems, numbered(`{"type":"x#","call_id":"#","content":1}`))},
	{"parts", responses, list(respParts, same(`{"type":"input_text","text":"a"}`))},
	{"assistant items", responses, list(respItems, same(`{"role":"assistant","content":"a"}`))},
	{"reasoning items", responses, list(respItems, same(`{"type":"reasoning","summary":[{"type":"summary_text","text":"a"}]}`))},
	{"reasoning and text items", responses, list(respItems, same(`{"type":"reasoning","summary":[{"text":"a"}]},{"role":"assistant","content":"a"}`))},
	{"summary", responses, list(`{"model":"m","input":[{"type":"reasoning","summary":[@]}]}`, same(`{}`))},
	{"calls", responses, list(respItems, numbered(`{"type":"function_call","call_id":"#","name":"f","arguments":"{}"}`))},
	{"long namespace calls", responses, list(respItems, numbered(`{"type":"function_call","call_id":"#","name":"f","namespace":"`+name256+`","arguments":"{}"}`))},
	{"call turns", responses, list(respItems, numbered(`{"type":"function_call","call_id":"#","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"#","output":"a"}`))},
	{"custom calls", responses, list(respItems, numbered(`{"type":"custom_tool_call","call_id":"#","name":"f","input":"a\n\u0001"},{"type":"custom_tool_call_output","call_id":"#","output":"a"}`))},
	{"dropped calls and outputs", responses, half(`{"model":"m","input":[@,@]}`, numbered(`{"type":"x","call_id":"#"}`), numbered(`{"type":"function_call_output","call_id":"#","output":"a"}`))},
	{"search calls", responses, list(respItems, same(`{"type":"tool_search_call","arguments":{}}`))},
	{"additional tools", responses, list(respItems, same(`{"type":"additional_tools","tools":[{"type":"function","name":"f"}]}`))},
	{"repeated search output", responses, func(size int) string {
		tools := fill(2000, numbered(`{"type":"function","name":"f#"}`))
		return list(respItems, numbered(`{"type":"tool_search_call","call_id":"#","arguments":{}},{"type":"tool_search_output","call_id":"#","tools":[`+tools+`]}`))(size)
	}},
	{"tools", responses, list(respTools, numbered(`{"type":"function","name":"f#"}`))},
	{"duplicate tools", responses, list(respTools, same(`{"type":"function","name":"f"}`))},
	{"conflicting tools", responses, list(respTools, numbered(`{"type":"function","name":"f"},{"type":"custom","name":"f"}`))},
	{"empty tools", responses, list(respTools, same(`{}`))},
	{"namespaces", responses, list(respTools, numbered(`{"type":"namespace","name":"n#","tools":[{"type":"function","name":"f"}]}`))},
	{"empty namespaces", responses, list(respTools, numbered(`{"type":"namespace","name":"n#"}`))},
	{"namespace tools", responses, list(`{"model":"m","input":"hi","tools":[{"type":"namespace","name":"n","tools":[@]}]}`, numbered(`{"type":"function","name":"f#"}`))},
	{"long namespace", responses, func(size int) string {
		// The limit on the name makes this row invalid at larger sizes, which is cheap.
		return half(`{"model":"m","input":"hi","tools":[{"type":"namespace","name":@,"tools":[@]}]}`, func(int) string { return `"` + strings.Repeat("n", size/2) + `"` }, numbered(`{"type":"function","name":"f#"}`))(size)
	}},
	{"longest valid namespace", responses, list(`{"model":"m","input":"hi","tools":[{"type":"namespace","name":"`+name256+`","tools":[@]}]}`, numbered(`{"type":"function","name":"f#"}`))},
	{"deep namespaces", responses, nested(respTools, `{"type":"namespace","name":"n","tools":[`, `{"type":"function","name":"f"}`, `]}`, 4900)},
	{"allowed tools", responses, half(`{"model":"m","input":"hi","tools":[@],"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[@]}}`, numbered(`{"type":"function","name":"f#"}`), numbered(`{"type":"function","name":"f#","namespace":"n"}`))},
	{"string input", responses, long(`{"model":"m","input":"@"}`, `a\n`)},
	{"large output", responses, long(`{"model":"m","input":[{"type":"function_call_output","call_id":"1","output":"@"}]}`, `a\n`)},
	{"large custom input", responses, long(`{"model":"m","input":[{"type":"custom_tool_call","call_id":"1","name":"f","input":"@"}]}`, `\"\\`)},
}

const (
	chatChunk = "data: {\"choices\":[{\"index\":0,\"delta\":%s}]}\n\n"
	chatEnd   = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	respEnd   = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\"}}\n\n"
	anthEnd   = "data: {\"type\":\"message_stop\"}\n\n"
)

func sse(open string, frame func(i int) string, end string) func(int) string {
	return func(size int) string {
		var b strings.Builder
		b.WriteString(open)
		for i := 0; b.Len() < size; i++ {
			b.WriteString(frame(i))
		}
		return b.String() + end
	}
}

func chatDelta(delta string) func(int) string {
	return func(i int) string { return fmt.Sprintf(chatChunk, strings.ReplaceAll(delta, "#", fmt.Sprint(i))) }
}

func data(format string) func(int) string {
	return func(i int) string { return "data: " + numbered(format)(i) + "\n\n" }
}

func cat(parts ...func(int) string) func(int) string {
	return func(i int) string {
		var s string
		for _, p := range parts {
			s += p(i)
		}
		return s
	}
}

// splitEverywhere streams text one byte at a time in the field that format leaves open.
func splitEverywhere(format, text string) func(int) string {
	return func(i int) string {
		b, _ := json.Marshal(text[i%len(text) : i%len(text)+1])
		return strings.Replace(format, "@", string(b), 1)
	}
}

var streamCases = []scalingCase{
	{"text", chat, sse("", chatDelta(`{"content":"a"}`), chatEnd)},
	{"thinking and text", chat, sse("", chatDelta(`{"reasoning":"a","content":"b"}`), chatEnd)},
	{"large delta", chat, func(size int) string {
		return fmt.Sprintf(chatChunk, `{"content":"`+strings.Repeat("a", size)+`"}`) + chatEnd
	}},
	{"call arguments", chat, sse(fmt.Sprintf(chatChunk, `{"tool_calls":[{"index":0,"id":"1","function":{"name":"f"}}]}`), chatDelta(`{"tool_calls":[{"index":0,"function":{"arguments":"a"}}]}`), chatEnd)},
	{"custom function arguments", chat, sse(fmt.Sprintf(chatChunk, `{"tool_calls":[{"index":0,"id":"1","function":{"name":"c","arguments":"{\"input\":\""}}]}`), splitEverywhere(fmt.Sprintf(chatChunk, `{"tool_calls":[{"index":0,"function":{"arguments":@}}]}`), `a\n\ud83d\ude00\"`), chatEnd)},
	{"unusual custom arguments", chat, sse(fmt.Sprintf(chatChunk, `{"tool_calls":[{"index":0,"id":"1","function":{"name":"c","arguments":"["}}]}`), chatDelta(`{"tool_calls":[{"index":0,"function":{"arguments":"a"}}]}`), chatEnd)},
	{"spaces before custom input", chat, sse(fmt.Sprintf(chatChunk, `{"tool_calls":[{"index":0,"id":"1","function":{"name":"c"}}]}`), chatDelta(`{"tool_calls":[{"index":0,"function":{"arguments":" "}}]}`), chatEnd)},
	{"longer text deltas", chat, sse("", chatDelta(`{"content":"`+text200+`"}`), chatEnd)},
	{"longer arguments", chat, sse(fmt.Sprintf(chatChunk, `{"tool_calls":[{"index":0,"id":"1","function":{"name":"f"}}]}`), chatDelta(`{"tool_calls":[{"index":0,"function":{"arguments":"`+text200+`"}}]}`), chatEnd)},
	{"longer custom arguments", chat, sse(fmt.Sprintf(chatChunk, `{"tool_calls":[{"index":0,"id":"1","function":{"name":"c","arguments":"{\"input\":\""}}]}`), chatDelta(`{"tool_calls":[{"index":0,"function":{"arguments":"`+text200+`"}}]}`), chatEnd)},
	{"longer unusual custom arguments", chat, sse(fmt.Sprintf(chatChunk, `{"tool_calls":[{"index":0,"id":"1","function":{"name":"c","arguments":"["}}]}`), chatDelta(`{"tool_calls":[{"index":0,"function":{"arguments":"`+text200+`"}}]}`), chatEnd)},
	{"parallel calls", chat, sse("", chatDelta(`{"tool_calls":[{"index":#,"id":"#","function":{"name":"f","arguments":"{}"}}]}`), chatEnd)},
	{"interleaved calls", chat, sse("", func(i int) string {
		return fmt.Sprintf(chatChunk, fmt.Sprintf(`{"tool_calls":[{"index":%d,"id":"%d","function":{"name":"f","arguments":" "}}]}`, i%50, i%50))
	}, chatEnd)},
	{"custom calls", chat, sse("", chatDelta(`{"tool_calls":[{"index":#,"id":"#","custom":{"name":"c","input":"a"}}]}`), chatEnd)},
	{"calls in one frame", chat, func(size int) string {
		return fmt.Sprintf(chatChunk, `{"tool_calls":[`+fill(size, numbered(`{"index":#}`))+`]}`) + chatEnd
	}},
	{"empty calls in one frame", chat, func(size int) string {
		return fmt.Sprintf(chatChunk, `{"tool_calls":[`+fill(size, same(`{}`))+`]}`) + chatEnd
	}},
	{"usage", chat, sse("", data(`{"choices":[{"delta":{"content":"a"}}],"usage":{"prompt_tokens":1,"completion_tokens":#}}`), chatEnd)},
	{"comments", chat, sse("", same(": a\n\n"), chatEnd)},
	{"data lines", chat, sse("", func(i int) string {
		if i == 0 {
			return "data: {\n"
		}
		return "data:\n"
	}, "data: \"choices\":[]}\n\n"+chatEnd)},

	{"text", messages, sse("data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\"}}\n\n", data(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"a"}}`), anthEnd)},
	{"signature", messages, sse("data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}\n\n", data(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"a"}}`), anthEnd)},
	{"blocks", messages, sse("", data(`{"type":"content_block_start","index":#,"content_block":{"type":"text","text":"a"}}`), anthEnd)},
	{"closed blocks", messages, sse("", cat(data(`{"type":"content_block_start","index":#,"content_block":{"type":"tool_use","id":"#","name":"f"}}`), data(`{"type":"content_block_stop","index":#}`)), anthEnd)},
	{"unknown blocks", messages, sse("", cat(data(`{"type":"content_block_start","index":#,"content_block":{"type":"x"}}`), data(`{"type":"content_block_stop","index":#}`)), anthEnd)},
	{"custom function arguments", messages, sse("data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"1\",\"name\":\"c\"}}\n\n", data(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"a"}}`), anthEnd)},

	{"text", responses, sse("", data(`{"type":"response.output_text.delta","output_index":0,"delta":"a"}`), respEnd)},
	{"content parts", responses, sse("", data(`{"type":"response.output_text.delta","output_index":0,"content_index":#,"delta":"a"}`), respEnd)},
	{"items", responses, sse("", cat(data(`{"type":"response.output_text.delta","output_index":#,"delta":"a"}`), data(`{"type":"response.output_item.done","output_index":#,"item":{"type":"message"}}`)), respEnd)},
	{"reasoning items", responses, sse("", data(`{"type":"response.output_item.done","output_index":#,"item":{"type":"reasoning","encrypted_content":"a"}}`), respEnd)},
	{"reasoning parts", responses, sse("", data(`{"type":"response.reasoning_text.delta","output_index":0,"summary_index":#,"delta":"a"}`), "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"reasoning\",\"encrypted_content\":\"a\"}}\n\n"+respEnd)},
	{"finished calls", responses, sse("", data(`{"type":"response.output_item.done","output_index":#,"item":{"type":"function_call","call_id":"#","name":"f","arguments":"{}"}}`), respEnd)},
	{"finished custom calls", responses, sse("", data(`{"type":"response.output_item.done","output_index":#,"item":{"type":"custom_tool_call","call_id":"#","name":"f","namespace":"n","input":"a"}}`), respEnd)},
	{"custom input", responses, sse("data: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"custom_tool_call\",\"call_id\":\"1\",\"name\":\"f\"}}\n\n", data(`{"type":"response.custom_tool_call_input.delta","output_index":0,"delta":"\n"}`), respEnd)},
	{"large finished call", responses, func(size int) string {
		return `data: {"type":"response.output_item.done","output_index":0,"item":{"type":"custom_tool_call","call_id":"1","name":"f","input":"` + strings.Repeat(`\"`, size/2) + "\"}}\n\n" + respEnd
	}},
}

var responseCases = []scalingCase{
	{"text", chat, long(`{"choices":[{"message":{"role":"assistant","content":"@"}}]}`, `a\n`)},
	{"parts", chat, list(`{"choices":[{"message":{"role":"assistant","content":[@]}}]}`, same(`{"type":"text","text":"a"}`))},
	{"calls", chat, list(`{"choices":[{"message":{"role":"assistant","tool_calls":[@]}}]}`, numbered(`{"id":"#","type":"function","function":{"name":"f","arguments":"{}"}}`))},
	{"custom calls", chat, list(`{"choices":[{"message":{"role":"assistant","tool_calls":[@]}}]}`, numbered(`{"id":"#","type":"function","function":{"name":"c","arguments":"{\"input\":\"a\"}"}}`))},
	{"text", messages, list(`{"content":[@]}`, same(`{"type":"text","text":"a"}`))},
	{"thinking", messages, list(`{"content":[@]}`, same(`{"type":"thinking","thinking":"a"},{"type":"text","text":"a"}`))},
	{"unknown blocks", messages, list(`{"content":[@]}`, numbered(`{"type":"x#"}`))},
	{"calls", messages, list(`{"content":[@]}`, numbered(`{"type":"tool_use","id":"#","name":"f","input":{}}`))},
	{"items", responses, list(`{"output":[@]}`, same(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"a"}]}`))},
	{"calls", responses, list(`{"output":[@]}`, numbered(`{"type":"function_call","call_id":"#","name":"f","namespace":"n","arguments":"{}"}`))},
}

type gateway struct {
	server       *proxy.Server
	upstreamBody string
	media        string
}

// editConversation allows every stage and changes each text of a conversation.
func editConversation(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Stage    string
		Messages []struct{ Parts []struct{ ID int } }
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if in.Stage != state.StageRequest {
		_, _ = io.WriteString(w, `{"decision":"allow"}`)
		return
	}
	edits := []string{}
	for _, m := range in.Messages {
		for _, p := range m.Parts {
			edits = append(edits, fmt.Sprintf(`{"id":%d,"text":"b"}`, p.ID))
		}
	}
	fmt.Fprintf(w, `{"decision":"allow","mutations":{"system_prompt_prefix":"p","messages":[%s]}}`, strings.Join(edits, ","))
}

func newGateway(t *testing.T, upstream protocol.ID, policy bool) *gateway {
	t.Helper()
	g := &gateway{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", g.media)
		_, _ = io.WriteString(w, g.upstreamBody)
	}))
	t.Cleanup(backend.Close)
	service := httptest.NewServer(http.HandlerFunc(editConversation))
	t.Cleanup(service.Close)

	var opts callout.Options
	o, err := proxy.ParseOptions([]string{"--sse-keepalive-seconds=0", "--callout-allow-cidrs=127.0.0.1/32"}, &opts)
	if err != nil {
		t.Fatal(err)
	}
	route := state.Route{SupportedProtocols: []string{string(upstream)}}
	cfg := state.ConfigSnapshot{Kong: backend.URL, Routes: map[string]state.Route{routeKey: route}}
	if policy {
		item := state.PolicyItem{ID: "p", URL: service.URL, Input: state.InputConversation, TimeoutMS: 5000, FailMode: state.FailOpen}
		request, output := item, item
		request.MaxRequestBytes, request.AllowMutations = state.MaxMaxRequestBytes, []string{"messages", "system_prompt_prefix"}
		output.InspectBlocks = []string{"text", "thinking", "tool_use"}
		cfg.Policies = map[string]state.PolicyChain{"global": {
			Request: []state.PolicyItem{request}, Response: []state.PolicyItem{output}, ResponseStream: []state.PolicyItem{output},
		}}
	}
	store := &state.Store{}
	if err := store.Apply(state.ConfigReplaceEvent(cfg)); err != nil {
		t.Fatal(err)
	}
	g.server = proxy.NewServer(o, store)
	g.server.Plugins = []proxy.Plugin{callout.New(opts).Factory()}
	return g
}

const routeKey = "/workspace/w/endpoint/e"

type discardWriter struct {
	header http.Header
	status int
}

func (d *discardWriter) Header() http.Header         { return d.header }
func (d *discardWriter) WriteHeader(status int)      { d.status = status }
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardWriter) Flush()                      {}

// cost is per byte of input.
type cost struct{ allocated, cpu float64 }

// cpuTime does not count the time that other processes take from this one.
func cpuTime(t *testing.T) time.Duration {
	t.Helper()
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		t.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

func (g *gateway) serve(t *testing.T, client protocol.ID, body string, inputBytes int) (cost, int) {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, routeKey+client.Path(), strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	w := &discardWriter{header: http.Header{}, status: http.StatusOK}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := cpuTime(t)
	g.server.ServeHTTP(w, r)
	cpu := cpuTime(t) - start
	runtime.ReadMemStats(&after)
	return cost{float64(after.TotalAlloc-before.TotalAlloc) / float64(inputBytes), float64(cpu) / float64(inputBytes)}, w.status
}

// plainRequest declares the custom tool that the stream and response rows call.
func plainRequest(client protocol.ID, stream bool) string {
	switch client {
	case chat:
		return fmt.Sprintf(`{"model":"m","stream":%t,"messages":[%s],"tools":[{"type":"custom","custom":{"name":"c"}}]}`, stream, hi)
	case responses:
		return fmt.Sprintf(`{"model":"m","stream":%t,"input":"hi","tools":[{"type":"custom","name":"c"}]}`, stream)
	default:
		return fmt.Sprintf(`{"model":"m","stream":%t,"max_tokens":9,"messages":[%s]}`, stream, hi)
	}
}

func TestCostFollowsSize(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector makes this test ten times slower and does not change what it finds")
	}
	defer debug.SetGCPercent(debug.SetGCPercent(400)) // less noise in the CPU time
	small := smallSize
	if s := os.Getenv("ICP_SCALING_SIZE"); s != "" {
		var err error
		if small, err = strconv.Atoi(s); err != nil {
			t.Fatal(err)
		}
	}
	emptyResponse := map[protocol.ID]string{chat: `{"choices":[{"message":{"role":"assistant"}}]}`, messages: `{"content":[]}`, responses: `{"output":[]}`}
	type pair struct {
		upstream protocol.ID
		policy   bool
	}
	gateways := map[pair]*gateway{}
	for _, upstream := range wires {
		for _, policy := range []bool{false, true} {
			g := newGateway(t, upstream, policy)
			g.media, g.upstreamBody = "application/json", emptyResponse[upstream]
			for _, client := range wires {
				g.serve(t, client, plainRequest(client, false), 1) // opens the connections
			}
			gateways[pair{upstream, policy}] = g
		}
	}

	for _, kind := range []struct {
		name  string
		cases []scalingCase
	}{{"request", requestCases}, {"stream", streamCases}, {"response", responseCases}} {
		for _, c := range kind.cases {
			t.Run(fmt.Sprintf("%s/%s/%s", kind.name, c.wire, c.name), func(t *testing.T) {
				size, limit := small, float64(maxAllocation)
				if dense, ok := denseAllocation[c.name]; ok {
					size, limit = min(size, maxDenseSize/sizeStep), dense
				}
				bodies := [2]string{c.body(size), c.body(size * sizeStep)}
				for _, other := range wires {
					for _, policy := range []bool{false, true} {
						// A policy reads the same content for every other protocol.
						if policy && other != c.wire {
							continue
						}
						client, upstream := c.wire, other
						if kind.name != "request" {
							client, upstream = other, c.wire
						}
						g := gateways[pair{upstream, policy}]
						g.media, g.upstreamBody = "application/json", emptyResponse[upstream]
						run := func(body string) (cost, int) {
							if kind.name == "request" {
								return g.serve(t, client, body, len(body))
							}
							g.upstreamBody = body
							if kind.name == "stream" {
								g.media = "text/event-stream"
							}
							return g.serve(t, client, plainRequest(client, kind.name == "stream"), len(body))
						}
						allowed, growth := limit, maxGrowth
						if policy {
							growth = max(growth, policyGrowth[c.name])
							allowed *= 2 // includes the policy service and one HTTP call for each output window
						}
						checkCost(t, fmt.Sprintf("%s to %s, policy %t", client, upstream, policy), bodies, allowed, growth, run)
					}
				}
			})
		}
	}
}

func checkCost(t *testing.T, name string, bodies [2]string, limit, growth float64, run func(body string) (cost, int)) {
	t.Helper()
	first, _ := run(bodies[0])
	last, status := run(bodies[1])
	allocated := last.allocated / first.allocated
	t.Logf("%s: status %d, %.0f allocated bytes/byte (growth %.2f), %.0f ns/byte (growth %.2f)",
		name, status, last.allocated, allocated, last.cpu, last.cpu/first.cpu)
	if allocated > growth {
		t.Errorf("%s: allocations grow faster than the input: %.0f to %.0f bytes/byte", name, first.allocated, last.allocated)
	}
	if last.allocated > limit {
		t.Errorf("%s: allocated %.0f bytes/byte, more than %.0f", name, last.allocated, limit)
	}
	if t.Failed() {
		return
	}
	limitCPU := maxCPUGrowth * first.cpu
	if len(bodies[0]) >= largeSize {
		limitCPU = largeGrowth * first.cpu
	}
	// Keep the best of several runs, but only for a case that looks slow.
	for range 10 {
		if last.cpu <= limitCPU {
			return
		}
		again, _ := run(bodies[1])
		last.cpu = min(last.cpu, again.cpu)
	}
	t.Errorf("%s: CPU time grows faster than the input: %.0f to %.0f ns/byte", name, first.cpu, last.cpu)
}
