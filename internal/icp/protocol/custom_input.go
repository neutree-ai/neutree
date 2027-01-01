package protocol

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

var (
	customInputStart = regexp.MustCompile(`^\s*\{\s*"input"\s*:\s*"`)
	maxInputStart    = 128
)

// customInput recovers the raw text of a custom tool from function arguments. Deltas of the
// usual {"input":"..."} shape pass through as they arrive. Any other shape is decided at the end.
type customInput struct {
	pending        string // arguments before the input text, then an incomplete escape
	inside, closed bool
	other          strings.Builder // all arguments, once they cannot have the usual shape
}

func customText(arguments string) string {
	var c customInput
	return c.push(arguments) + c.close()
}

func (c *customInput) push(s string) string {
	if c.closed {
		return ""
	}

	if c.other.Len() > 0 {
		c.other.WriteString(s)
		return ""
	}

	c.pending += s

	if !c.inside {
		start := customInputStart.FindString(c.pending)
		if start == "" {
			if len(c.pending) > maxInputStart {
				c.other.WriteString(c.pending)
			}

			return ""
		}

		c.inside, c.pending = true, c.pending[len(start):]
	}

	return c.text()
}

func (c *customInput) text() string {
	var out strings.Builder

	for {
		i := strings.IndexAny(c.pending, `"\`)
		if i < 0 {
			out.WriteString(c.pending)
			c.pending = ""

			return out.String()
		}

		out.WriteString(c.pending[:i])

		c.pending = c.pending[i:]

		if c.pending[0] == '"' {
			c.pending, c.closed = "", true
			return out.String()
		}

		text, size := unescape(c.pending)
		if size == 0 {
			return out.String()
		}

		out.WriteString(text)

		c.pending = c.pending[size:]
	}
}

func (c *customInput) close() string {
	if c.closed {
		return ""
	}

	c.closed = true

	switch {
	case c.inside:
		return c.pending
	case c.other.Len() > 0:
		return looseCustomText(c.other.String())
	default:
		return looseCustomText(c.pending)
	}
}

// looseCustomText accepts the shapes that a model can produce in place of {"input":"..."}.
func looseCustomText(arguments string) string {
	var text string
	if json.Unmarshal([]byte(arguments), &text) == nil {
		return text
	}

	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(arguments), &fields) != nil {
		return arguments
	}

	raw, ok := fields["input"]
	if !ok && len(fields) == 1 {
		raw = slices.Collect(maps.Values(fields))[0]
	}

	switch {
	case len(fields) == 0:
		return ""
	case json.Unmarshal(raw, &text) == nil:
		return text
	case ok:
		return string(raw)
	default:
		return arguments
	}
}

var simpleEscapes = map[byte]string{'"': `"`, '\\': `\`, '/': "/", 'b': "\b", 'f': "\f", 'n': "\n", 'r': "\r", 't': "\t"}

// unescape decodes the JSON escape at the start of s. Size 0 means that more input is needed.
func unescape(s string) (text string, size int) {
	if len(s) < 2 {
		return "", 0
	}

	if s[1] != 'u' {
		if text, ok := simpleEscapes[s[1]]; ok {
			return text, 2
		}

		return s[:1], 1
	}

	if len(s) < 6 {
		return "", 0
	}

	high, err := strconv.ParseUint(s[2:6], 16, 16)
	if err != nil {
		return s[:1], 1
	}

	if !utf16.IsSurrogate(rune(high)) {
		return string(rune(high)), 6
	}

	rest := s[6:]
	if len(rest) < 6 && (rest == "" || rest == `\` || strings.HasPrefix(rest, `\u`)) {
		return "", 0
	}

	if strings.HasPrefix(rest, `\u`) {
		low, err := strconv.ParseUint(rest[2:6], 16, 16)
		if r := utf16.DecodeRune(rune(high), rune(low)); err == nil && r != '\uFFFD' {
			return string(r), 12
		}
	}

	return "\uFFFD", 6
}
