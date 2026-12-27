package protocol

import (
	"encoding/json"
	"net/http"
	"strings"
)

const permissionError = "permission_error"

func httpErrorType(status int, fallback string) string {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request_error"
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

	detail := map[string]string{"message": message, "type": kind}

	body := map[string]any{"error": detail}
	if client == AnthropicMessages {
		body["type"] = "error"
	} else if !isNull(upstream.Error.Code) {
		var code string
		if json.Unmarshal(upstream.Error.Code, &code) == nil {
			detail["code"] = code
		}
	}

	b, _ := json.Marshal(body)

	return b
}
