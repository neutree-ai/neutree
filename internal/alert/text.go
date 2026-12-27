package alert

import (
	"strings"
	"unicode"
)

// SanitizeText makes text from a remote answer safe to store: invalid UTF-8
// becomes U+FFFD and control characters become spaces. PostgreSQL rejects NUL
// in text and jsonb, which would fail the whole write.
func SanitizeText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}

		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
}
