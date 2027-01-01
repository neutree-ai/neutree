package protocol

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

const (
	permissionError = "permission_error"
	invalidRequest  = "invalid_request_error"
	overloadedError = "overloaded_error"
)

const statusOverloaded = 529 // Anthropic's status, which net/http does not name

// ContextOverflow is the OpenAI error code that lets an agent compact its history and retry.
const ContextOverflow = "context_length_exceeded"

// Claude Code recognizes an overflow by these texts.
const (
	promptTooLong    = "prompt is too long"
	outputOverLimit  = "input length and `max_tokens` exceed context limit"
	maxContextLength = "maximum context length"
)

// overflowMessage matches the start of the overflow errors of Anthropic and vLLM, which have no code for them.
// A validation error can repeat the client's input, so the text is not searched for anywhere else.
var overflowMessage = regexp.MustCompile("^(?:" + strings.Join([]string{
	promptTooLong + `: \d+ tokens? > \d+`,
	outputOverLimit + `: \d+ \+ \d+ > \d+`,
	`This model's ` + maxContextLength + ` is \d+ tokens\.`,
	`The decoder prompt \(length \d+\) (?:plus the number of requested output tokens \(at least 1\) )?is longer than the maximum model length of \d+`,
}, "|") + ")")

type wireError struct {
	Type    string
	Code    json.RawMessage
	Message string
}

func (e wireError) overflow() bool {
	var code string
	_ = json.Unmarshal(e.Code, &code)

	return code == ContextOverflow || overflowMessage.MatchString(e.Message)
}

// kind returns ContextOverflow, overloadedError, or "" for an error that clients do not handle in a special way.
func (e wireError) kind() string {
	switch {
	case e.overflow():
		return ContextOverflow
	case e.Type == overloadedError:
		return overloadedError
	default:
		return ""
	}
}

// anthropicOverflowMessage adds the text that Messages clients match, because their errors have no code.
func anthropicOverflowMessage(message string) string {
	for _, known := range []string{promptTooLong, outputOverLimit, maxContextLength} {
		if strings.Contains(message, known) {
			return message
		}
	}

	return promptTooLong + ": " + message
}

func httpErrorType(status int, fallback string) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return invalidRequest
	case http.StatusUnauthorized:
		return "authentication_error"
	case http.StatusForbidden:
		return permissionError
	case http.StatusNotFound:
		return "not_found_error"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusTooManyRequests:
		return "rate_limit_error"
	case statusOverloaded:
		return overloadedError
	default:
		if status >= http.StatusInternalServerError {
			return "api_error"
		}

		return fallback
	}
}

// UpstreamErrorEnvelope preserves the upstream diagnostic with the client's error envelope.
// Kong may supply just a message on authentication or quota rejection.
func UpstreamErrorEnvelope(client ID, status int, raw []byte, sameWire bool) []byte {
	var upstream struct {
		Type, Message string
		Error         struct {
			Type    string
			Code    json.RawMessage
			Message *string
		}
	}

	err := json.Unmarshal(raw, &upstream)
	if err == nil && sameWire && upstream.Error.Message != nil {
		if client != AnthropicMessages || (upstream.Type == "error" && upstream.Error.Type != "") {
			return raw
		}
	}

	var message string
	if upstream.Error.Message != nil {
		message = *upstream.Error.Message
	}

	if message == "" {
		message = upstream.Message
	}

	overflow := (status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge) &&
		wireError{Code: upstream.Error.Code, Message: message}.overflow()

	if message == "" {
		message = strings.TrimSpace(string(raw))
	}

	if message == "" {
		message = http.StatusText(status)
	}

	kind := upstream.Error.Type
	if kind == "" || client == AnthropicMessages {
		kind = httpErrorType(status, "api_error")
	}

	if client == AnthropicMessages && status >= http.StatusInternalServerError && upstream.Error.Type == overloadedError {
		kind = overloadedError
	}

	if overflow && client == AnthropicMessages {
		message = anthropicOverflowMessage(message)
	}

	detail := map[string]string{"message": message, "type": kind}

	body := map[string]any{"error": detail}

	switch {
	case client == AnthropicMessages:
		body["type"] = "error"
	case overflow:
		detail["code"] = ContextOverflow
	case !isNull(upstream.Error.Code):
		var code string
		if json.Unmarshal(upstream.Error.Code, &code) == nil {
			detail["code"] = code
		}
	}

	b, _ := json.Marshal(body)

	return b
}
