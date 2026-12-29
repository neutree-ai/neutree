package calloutbuiltin

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/neutree-ai/neutree/internal/icp/plugins/callout"
	"github.com/neutree-ai/neutree/internal/icp/state"
)

const (
	pathContentGuardrail = "/v1/content-guardrail"
	actionDeny           = "deny"
	piiEmail             = "email"
	piiCreditCard        = "credit_card"
	piiPhone             = "cn_phone"
	piiIDCard            = "cn_id_card"
)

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
	typ   string
}

var (
	phonePattern = regexp.MustCompile(`1[3-9][0-9]{9}`)
	idPattern    = regexp.MustCompile(`[1-9][0-9]{16}[0-9Xx]`)
)

var supportedPIITypes = [...]string{piiEmail, piiCreditCard, piiPhone, piiIDCard}

// SupportedPIITypes returns the built-in PII types in their display order.
func SupportedPIITypes() []string {
	return append([]string(nil), supportedPIITypes[:]...)
}

// IsSupportedPIIType reports whether typ is a built-in PII type.
func IsSupportedPIIType(typ string) bool {
	for _, supported := range supportedPIITypes {
		if typ == supported {
			return true
		}
	}

	return false
}

//nolint:wsl
func (p guardrailParams) validate() error {
	if len(p.Keywords) > 32 || len(p.PIITypes) > len(supportedPIITypes) || len(p.Keywords)+len(p.PIITypes) == 0 {
		return errors.New("content_guardrail requires up to 32 keywords or 4 pii_types")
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

	seen := map[string]bool{}
	for _, typ := range p.PIITypes {
		if !IsSupportedPIIType(typ) || seen[typ] {
			return errors.New("unsupported pii_type")
		}
		seen[typ] = true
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

	if request.Stage == state.StageRequest && request.RequestPayload != nil {
		return evaluateMessages(request.Messages, params)
	}
	if request.Stage == state.StageResponse && request.ResponsePayload != nil {
		return evaluateBlocks(request.Blocks, params)
	}
	if request.Stage == state.StageResponseStream && request.StreamPayload != nil && request.Window != nil {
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
			maps.Copy(tags, result.tags)
			if deny {
				return denyResponse(params.DenyMessage, tags), nil
			}
			if result.text != part.Text {
				edits = append(edits, map[string]any{"id": part.ID, "text": result.text})
			}
		}
	}
	mutations := map[string]any{}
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
		maps.Copy(tags, result.tags)
		if deny {
			return denyResponse(params.DenyMessage, tags), nil
		}
		if result.text != block.Text {
			edits = append(edits, map[string]any{"id": block.ID, "text": result.text})
		}
	}
	mutations := map[string]any{}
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
	maps.Copy(tags, result.tags)
	mutations := map[string]any{}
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
			switch typ {
			case piiEmail:
				matches = append(matches, findEmailMatches(text)...)
			case piiCreditCard:
				matches = append(matches, findCreditCardMatches(text)...)
			default:
				pattern := phonePattern
				if typ == piiIDCard {
					pattern = idPattern
				}
				for _, indexes := range pattern.FindAllStringIndex(text, -1) {
					if !boundedPII(text, indexes[0], indexes[1], typ) {
						continue
					}
					matches = append(matches, match{start: indexes[0], end: indexes[1], text: text[indexes[0]:indexes[1]], typ: typ})
				}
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

//nolint:wsl
func boundedPII(text string, start, end int, typ string) bool {
	if typ == piiEmail {
		return emailBoundary(text, start, end)
	}
	if typ == piiCreditCard {
		return cardBoundary(text, start, end, strings.Contains(text[start:end], "-"))
	}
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
func findEmailMatches(text string) []match {
	matches := make([]match, 0)
	for at := 0; at < len(text); at++ {
		if text[at] != '@' {
			continue
		}

		start := at
		for start > 0 && emailLocalByte(text[start-1]) {
			start--
		}
		local := text[start:at]
		if !validEmailLocal(local) {
			continue
		}

		end, ok := scanEmailDomain(text, at+1)
		if !ok || !emailBoundary(text, start, end) {
			continue
		}

		matches = append(matches, match{start: start, end: end, text: text[start:end], typ: piiEmail})
	}

	return matches
}

func emailLocalByte(b byte) bool {
	return asciiAlphaNum(b) || strings.ContainsRune("_%+-.", rune(b))
}

func validEmailLocal(local string) bool {
	if len(local) == 0 || len(local) > 64 || local[0] == '.' || local[len(local)-1] == '.' {
		return false
	}

	for i := 0; i < len(local); i++ {
		if !emailLocalByte(local[i]) || local[i] == '.' && i+1 < len(local) && local[i+1] == '.' {
			return false
		}
	}

	return true
}

//nolint:wsl
func scanEmailDomain(text string, start int) (int, bool) {
	if start >= len(text) {
		return 0, false
	}

	position := start
	labels := 0
	for {
		labelStart := position
		for position < len(text) && (asciiAlphaNum(text[position]) || text[position] == '-') {
			position++
		}
		if position == labelStart {
			break
		}

		label := text[labelStart:position]
		if len(label) > 63 || !asciiAlphaNum(label[0]) || !asciiAlphaNum(label[len(label)-1]) {
			return 0, false
		}
		labels++

		if position >= len(text) || text[position] != '.' || position+1 >= len(text) || !asciiAlphaNum(text[position+1]) {
			break
		}
		position++
	}

	if labels < 2 || position-start > 61 {
		return 0, false
	}

	domain := text[start:position]
	lastDot := strings.LastIndexByte(domain, '.')
	tld := domain[lastDot+1:]
	if len(tld) < 2 || len(tld) > 24 {
		return 0, false
	}
	for i := 0; i < len(tld); i++ {
		if !asciiLetter(tld[i]) {
			return 0, false
		}
	}

	return position, true
}

//nolint:wsl
func emailBoundary(text string, start, end int) bool {
	if start > 0 && (emailLocalByte(text[start-1]) || text[start-1] == '@') {
		return false
	}
	if start >= 2 && text[start-1] == '.' && asciiAlphaNum(text[start-2]) {
		return false
	}
	if end < len(text) && (asciiAlphaNum(text[end]) || text[end] == '_') {
		return false
	}
	if end+1 < len(text) && (text[end] == '.' || text[end] == '-') && asciiAlphaNum(text[end+1]) {
		return false
	}

	return true
}

//nolint:wsl
func findCreditCardMatches(text string) []match {
	matches := make([]match, 0)
	for i := 0; i < len(text); {
		if !asciiDigit(text[i]) || i > 0 && asciiDigit(text[i-1]) {
			i++
			continue
		}

		if end, ok := scanContinuousCard(text, i); ok {
			matches = append(matches, match{start: i, end: end, text: text[i:end], typ: piiCreditCard})
			i = end
			continue
		}

		if end, ok := scanHyphenCard(text, i); ok {
			matches = append(matches, match{start: i, end: end, text: text[i:end], typ: piiCreditCard})
			i = end
			continue
		}

		if spaceMatches := scanSpaceCards(text, i); len(spaceMatches) > 0 {
			matches = append(matches, spaceMatches...)
		}
		i++
	}

	return matches
}

//nolint:wsl
func scanContinuousCard(text string, start int) (int, bool) {
	end := start
	for end < len(text) && asciiDigit(text[end]) {
		end++
	}
	if end-start < 13 || end-start > 19 || !luhnValid(text[start:end]) || !cardBoundary(text, start, end, false) {
		return 0, false
	}

	return end, true
}

//nolint:wsl
func scanHyphenCard(text string, start int) (int, bool) {
	position := start
	groups := make([]string, 0, 5)
	for {
		groupStart := position
		for position < len(text) && asciiDigit(text[position]) {
			position++
		}
		if position == groupStart {
			return 0, false
		}
		groups = append(groups, text[groupStart:position])
		if position >= len(text) || text[position] != '-' || position+1 >= len(text) || !asciiDigit(text[position+1]) {
			break
		}
		position++
	}
	if len(groups) < 3 || len(groups) > 5 || len(groups[0]) != 4 || !validCardGroups(groups[1:]) {
		return 0, false
	}

	digits := strings.Join(groups, "")
	if len(digits) < 13 || len(digits) > 19 || !luhnValid(digits) || !cardBoundary(text, start, position, true) {
		return 0, false
	}

	return position, true
}

//nolint:wsl
func scanSpaceCards(text string, start int) []match {
	groups := make([]string, 0, 6)
	ends := make([]int, 0, 6)
	position := start
	for {
		groupStart := position
		for position < len(text) && asciiDigit(text[position]) {
			position++
		}
		if position == groupStart {
			break
		}
		groups = append(groups, text[groupStart:position])
		ends = append(ends, position)
		if position >= len(text) || text[position] != ' ' || position+1 >= len(text) || !asciiDigit(text[position+1]) {
			break
		}
		position++
	}

	if len(groups) < 3 || len(groups[0]) != 4 {
		return nil
	}

	for count := min(len(groups), 5); count >= 3; count-- {
		if !validCardGroups(groups[1:count]) {
			continue
		}
		digits := strings.Join(groups[:count], "")
		if len(digits) < 13 || len(digits) > 19 || !luhnValid(digits) || !cardBoundary(text, start, ends[count-1], false) {
			continue
		}
		return []match{{start: start, end: ends[count-1], text: text[start:ends[count-1]], typ: piiCreditCard}}
	}

	return nil
}

func validCardGroups(groups []string) bool {
	for _, group := range groups {
		if len(group) < 3 || len(group) > 6 {
			return false
		}
	}

	return true
}

//nolint:wsl
func cardBoundary(text string, start, end int, hyphen bool) bool {
	if start > 0 && asciiAlphaNum(text[start-1]) || end < len(text) && asciiAlphaNum(text[end]) {
		return false
	}
	if hyphen {
		if start >= 2 && text[start-1] == '-' && asciiDigit(text[start-2]) || end+1 < len(text) && text[end] == '-' && asciiDigit(text[end+1]) {
			return false
		}
	}

	return true
}

//nolint:wsl
func luhnValid(digits string) bool {
	if strings.Trim(digits, "0") == "" {
		return false
	}

	sum := 0
	parity := len(digits) % 2
	for i := 0; i < len(digits); i++ {
		digit := int(digits[i] - '0')
		if i%2 == parity {
			digit *= 2
			if digit > 9 {
				digit -= 9
			}
		}
		sum += digit
	}

	return sum%10 == 0
}

func asciiDigit(b byte) bool { return b >= '0' && b <= '9' }

func asciiLetter(b byte) bool { return b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' }

func asciiAlphaNum(b byte) bool { return asciiDigit(b) || asciiLetter(b) }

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
		builder.WriteString(maskPII(item.typ, item.text))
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
		if matches[i].end != matches[j].end {
			return matches[i].end > matches[j].end
		}
		return piiPriority(matches[i].typ) < piiPriority(matches[j].typ)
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
func piiPriority(typ string) int {
	switch typ {
	case piiIDCard:
		return 0
	case piiCreditCard:
		return 1
	case piiEmail:
		return 2
	default:
		return 3
	}
}

//nolint:wsl
func maskPII(typ, value string) string {
	switch typ {
	case piiPhone:
		return value[:3] + "****" + value[7:]
	case piiIDCard:
		return value[:3] + strings.Repeat("*", 11) + value[len(value)-4:]
	case piiEmail:
		localEnd := strings.IndexByte(value, '@')
		local := value[:localEnd]
		if len(local) == 1 {
			return "***" + value[localEnd:]
		}
		return local[:1] + "***" + value[localEnd:]
	case piiCreditCard:
		digitCount := 0
		for i := 0; i < len(value); i++ {
			if asciiDigit(value[i]) {
				digitCount++
			}
		}
		visibleFrom := digitCount - 4
		seen := 0
		var builder strings.Builder
		for i := 0; i < len(value); i++ {
			if !asciiDigit(value[i]) {
				builder.WriteByte(value[i])
				continue
			}
			if seen >= visibleFrom {
				builder.WriteByte(value[i])
			} else {
				builder.WriteByte('*')
			}
			seen++
		}
		return builder.String()
	}
	return value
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
