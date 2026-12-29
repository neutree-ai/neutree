package calloutbuiltin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	pathHeaderModifier   = "/v1/header-modifier"
	pathSystemPrompt     = "/v1/system-prompt"
	pathContentGuardrail = "/v1/content-guardrail"
	stageRequest         = "request"
	trueValue            = "true"
	actionDeny           = "deny"
	piiIDCard            = "cn_id_card"
)

type headerModifierParams struct {
	Headers []headerEntry `json:"headers"`
}

type headerEntry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type systemPromptParams struct {
	Prefix string `json:"prefix"`
}

type guardrailParams struct {
	Keywords      []string `json:"keywords,omitempty"`
	KeywordAction string   `json:"keyword_action,omitempty"`
	DenyMessage   string   `json:"deny_message,omitempty"`
	PIITypes      []string `json:"pii_types,omitempty"`
	PIIAction     string   `json:"pii_action,omitempty"`
}

type match struct {
	start int
	end   int
	text  string
}

var (
	phonePattern = regexp.MustCompile(`1[3-9][0-9]{9}`)
	idPattern    = regexp.MustCompile(`[1-9][0-9]{16}[0-9Xx]`)
)

// Handler serves the stateless built-in policy endpoints.
//
//nolint:wsl
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthz)
	mux.HandleFunc(pathHeaderModifier, endpoint(headerModifier))
	mux.HandleFunc(pathSystemPrompt, endpoint(systemPrompt))
	mux.HandleFunc(pathContentGuardrail, endpoint(contentGuardrail))
	return mux
}

//nolint:wsl
func healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.WriteHeader(http.StatusOK)
}

type evaluator func(callout.Request) (callout.Response, error)

//nolint:wsl
func endpoint(evaluate evaluator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var request callout.Request
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.APIVersion != "v1" {
			http.Error(w, "api_version must be v1", http.StatusBadRequest)
			return
		}
		response, err := evaluate(request)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}
}

//nolint:wsl
func headerModifier(request callout.Request) (callout.Response, error) {
	if request.Stage != stageRequest {
		return callout.Response{}, errors.New("header_modifier requires request stage")
	}
	var params headerModifierParams
	if err := decodeParams(request.Params, &params); err != nil {
		return callout.Response{}, err
	}
	if len(params.Headers) < 1 || len(params.Headers) > 8 {
		return callout.Response{}, errors.New("header_modifier requires 1 to 8 headers")
	}
	values := make(map[string]string, len(params.Headers))
	seen := make(map[string]bool, len(params.Headers))
	for _, header := range params.Headers {
		if len(header.Name) > 128 || state.ValidatePolicyHeaderName(header.Name) != nil {
			return callout.Response{}, errors.New("invalid or forbidden header name")
		}
		if len(header.Value) > 8192 || !httpguts.ValidHeaderFieldValue(header.Value) {
			return callout.Response{}, errors.New("invalid header value")
		}
		key := strings.ToLower(header.Name)
		if seen[key] {
			return callout.Response{}, errors.New("duplicate header name")
		}
		seen[key] = true
		values[header.Name] = header.Value
	}
	return allowTags(map[string]string{"header_modifier_applied": trueValue}, map[string]any{"set_headers": values}), nil
}

//nolint:wsl
func systemPrompt(request callout.Request) (callout.Response, error) {
	if request.Stage != stageRequest {
		return callout.Response{}, errors.New("system_prompt requires request stage")
	}
	var params systemPromptParams
	if err := decodeParams(request.Params, &params); err != nil {
		return callout.Response{}, err
	}
	if !validText(params.Prefix, 4096) {
		return callout.Response{}, errors.New("prefix must be nonblank UTF-8 text")
	}
	return allowTags(map[string]string{"system_prompt_applied": trueValue}, map[string]any{"system_prompt_prefix": params.Prefix}), nil
}

func validText(value string, limit int) bool {
	return len(value) <= limit && utf8.ValidString(value) && strings.TrimSpace(value) != ""
}

func (p guardrailParams) validate() error {
	if len(p.Keywords) > 32 || len(p.PIITypes) > 2 || len(p.Keywords)+len(p.PIITypes) == 0 {
		return errors.New("content_guardrail requires up to 32 keywords or 2 pii_types")
	}

	if len(p.Keywords) > 0 && p.KeywordAction != actionDeny && p.KeywordAction != "audit" {
		return errors.New("keyword_action must be deny or audit")
	}

	for _, keyword := range p.Keywords {
		if !validText(keyword, 64) {
			return errors.New("keyword must be 1 to 64 nonblank UTF-8 bytes")
		}
	}

	if p.DenyMessage != "" && (len(p.Keywords) == 0 || p.KeywordAction != actionDeny || !validText(p.DenyMessage, 512)) {
		return errors.New("invalid deny_message")
	}

	if len(p.PIITypes) > 0 && p.PIIAction != "mask" && p.PIIAction != "audit" {
		return errors.New("pii_action must be mask or audit")
	}

	for _, typ := range p.PIITypes {
		if typ != "cn_phone" && typ != piiIDCard {
			return errors.New("unsupported pii_type")
		}
	}

	return nil
}

//nolint:wsl
func contentGuardrail(request callout.Request) (callout.Response, error) {
	var params guardrailParams
	if err := decodeParams(request.Params, &params); err != nil {
		return callout.Response{}, err
	}
	if err := params.validate(); err != nil {
		return callout.Response{}, err
	}

	if request.Stage == stageRequest && request.RequestPayload != nil {
		return evaluateMessages(request.Messages, params)
	}
	if request.Stage == "response" && request.ResponsePayload != nil {
		return evaluateBlocks(request.Blocks, params)
	}
	if request.Stage == "response_stream" && request.StreamPayload != nil && request.Window != nil {
		return evaluateWindow(*request.Window, params)
	}
	return callout.Response{}, errors.New("content_guardrail received unsupported stage payload")
}

//nolint:wsl
func evaluateMessages(messages []callout.Message, params guardrailParams) (callout.Response, error) {
	edits := make([]map[string]any, 0)
	tags := map[string]string{"guardrail_checked": trueValue}
	for _, message := range messages {
		for _, part := range message.Parts {
			result, deny := inspectText(part.Text, params, 0, len(part.Text))
			mergeTags(tags, result.tags)
			if deny {
				return denyResponse(params.DenyMessage, tags), nil
			}
			if result.text != part.Text {
				edits = append(edits, map[string]any{"id": part.ID, "text": result.text})
			}
		}
	}
	mutations := map[string]any{"audit_tags": tags}
	if len(edits) > 0 {
		mutations["messages"] = edits
	}
	return allowTags(tags, mutations), nil
}

//nolint:wsl
func evaluateBlocks(blocks []callout.Block, params guardrailParams) (callout.Response, error) {
	edits := make([]map[string]any, 0)
	tags := map[string]string{"guardrail_checked": trueValue}
	for _, block := range blocks {
		if block.Type != "text" && block.Type != "refusal" {
			continue
		}
		result, deny := inspectText(block.Text, params, 0, len(block.Text))
		mergeTags(tags, result.tags)
		if deny {
			return denyResponse(params.DenyMessage, tags), nil
		}
		if result.text != block.Text {
			edits = append(edits, map[string]any{"id": block.ID, "text": result.text})
		}
	}
	mutations := map[string]any{"audit_tags": tags}
	if len(edits) > 0 {
		mutations["text"] = edits
	}
	return allowTags(tags, mutations), nil
}

//nolint:wsl
func evaluateWindow(window callout.StreamWindow, params guardrailParams) (callout.Response, error) {
	text := window.ContextTail + window.Text + window.Lookahead
	start := len(window.ContextTail)
	end := start + len(window.Text)
	result, deny := inspectText(text, params, start, end)
	if deny {
		return denyResponse(params.DenyMessage, result.tags), nil
	}
	tags := map[string]string{"guardrail_checked": trueValue}
	mergeTags(tags, result.tags)
	mutations := map[string]any{"audit_tags": tags}
	if result.text != window.Text {
		mutations["text"] = result.text
	}
	return allowTags(tags, mutations), nil
}

type inspection struct {
	text string
	tags map[string]string
}

//nolint:gocyclo,wsl
func inspectText(text string, params guardrailParams, activeStart, activeEnd int) (inspection, bool) {
	tags := map[string]string{}
	keywordMatched := false
	for _, keyword := range params.Keywords {
		for offset := 0; ; {
			index := strings.Index(text[offset:], keyword)
			if index < 0 {
				break
			}
			index += offset
			if index >= activeStart && index < activeEnd {
				keywordMatched = true
				tags["keyword_match"] = trueValue
				tags["keyword_action"] = params.KeywordAction
				if params.KeywordAction == actionDeny {
					return inspection{tags: tags}, true
				}
				break
			}
			if index < activeStart {
				offset = index + 1
			} else {
				offset = index + len(keyword)
			}
			if offset >= len(text) {
				break
			}
		}
		if keywordMatched {
			break
		}
	}
	matches := make([]match, 0)
	if len(params.PIITypes) > 0 {
		for _, typ := range params.PIITypes {
			pattern := phonePattern
			if typ == piiIDCard {
				pattern = idPattern
			}
			for _, indexes := range pattern.FindAllStringIndex(text, -1) {
				if !boundedPII(text, indexes[0], indexes[1], typ) {
					continue
				}
				matches = append(matches, match{start: indexes[0], end: indexes[1], text: text[indexes[0]:indexes[1]]})
			}
		}
	}
	for _, item := range matches {
		if item.start >= activeStart && item.start < activeEnd {
			tags["pii_match"] = trueValue
			tags["pii_action"] = params.PIIAction
			break
		}
	}
	if params.PIIAction != "mask" {
		return inspection{text: text[activeStart:activeEnd], tags: tags}, false
	}
	return inspection{text: rewrite(text, matches, activeStart, activeEnd), tags: tags}, false
}

func boundedPII(text string, start, end int, typ string) bool {
	if start > 0 && piiBoundary(text[start-1], typ) || end < len(text) && piiBoundary(text[end], typ) {
		return false
	}

	return true
}

//nolint:wsl
func piiBoundary(b byte, typ string) bool {
	if typ == piiIDCard {
		return b >= '0' && b <= '9' || b == 'X' || b == 'x'
	}
	return b >= '0' && b <= '9'
}

//nolint:wsl
func rewrite(text string, matches []match, start, end int) string {
	selected := selectMatches(matches)
	var builder strings.Builder
	cursor := start
	for _, item := range selected {
		if item.end <= start || item.start >= end {
			continue
		}
		if item.start < start {
			if item.end > cursor {
				cursor = min(item.end, end)
			}
			continue
		}
		if item.start >= end {
			break
		}
		builder.WriteString(text[cursor:item.start])
		builder.WriteString(maskPII(item.text))
		cursor = min(item.end, end)
	}
	if cursor < end {
		builder.WriteString(text[cursor:end])
	}
	return builder.String()
}

//nolint:wsl
func selectMatches(matches []match) []match {
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].start != matches[j].start {
			return matches[i].start < matches[j].start
		}
		return matches[i].end > matches[j].end
	})
	selected := make([]match, 0, len(matches))
	lastEnd := -1
	for _, item := range matches {
		if item.start < lastEnd {
			continue
		}
		selected = append(selected, item)
		lastEnd = item.end
	}
	return selected
}

//nolint:wsl
func maskPII(value string) string {
	if len(value) == 11 {
		return value[:3] + "****" + value[7:]
	}
	return value[:3] + strings.Repeat("*", 11) + value[len(value)-4:]
}

//nolint:wsl
func decodeParams(raw json.RawMessage, target any) error {
	if len(raw) == 0 {
		return errors.New("params are required")
	}
	if !utf8.Valid(raw) {
		return errors.New("params must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}

	return nil
}

//nolint:wsl
func allowTags(tags map[string]string, values map[string]any) callout.Response {
	mutations := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		encoded, _ := json.Marshal(value)
		mutations[key] = encoded
	}
	encoded, _ := json.Marshal(tags)
	mutations["audit_tags"] = encoded
	return callout.Response{Decision: "allow", Mutations: mutations}
}

//nolint:wsl
func denyResponse(message string, tags map[string]string) callout.Response {
	if message == "" {
		message = "request blocked by content guardrail"
	}
	tags["guardrail_checked"] = trueValue
	encoded, _ := json.Marshal(tags)
	return callout.Response{
		Decision: "deny",
		Deny:     &callout.Deny{HTTPStatus: http.StatusForbidden, Code: "content_keyword_blocked", Message: message},
		Mutations: map[string]json.RawMessage{
			"audit_tags": encoded,
		},
	}
}

func mergeTags(dst, src map[string]string) {
	for key, value := range src {
		dst[key] = value
	}
}

//nolint:wsl
