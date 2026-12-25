package util

import "testing"

func TestIsHTTPOrHTTPSURL(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"http://example.com", true},
		{"https://example.com", true},
		{"https://example.com:8428", true},
		{"http://127.0.0.1:8428", true},
		{"https://[::1]:8428", true},
		{"ftp://example.com", false},
		{"example.com", false},
		{"", false},
		{"   https://example.com   ", true},
		{"http:/example.com", false},
		{"http://:8428", false},
	}

	for _, tt := range tests {
		got := IsHTTPOrHTTPSURL(tt.input)
		if got != tt.want {
			t.Errorf("IsHTTPOrHTTPSURL(%q) = %v; want %v", tt.input, got, tt.want)
		}
	}
}

func TestParseHTTPURL(t *testing.T) {
	for _, s := range []string{"http://example.com", "https://example.com:8443/a?b=c"} {
		if _, err := ParseHTTPURL(s); err != nil {
			t.Errorf("ParseHTTPURL(%q) = %v", s, err)
		}
	}

	for _, s := range []string{"", "ftp://example.com", "http://", "http://:80", "example.com", "http://a b/%zz"} {
		if _, err := ParseHTTPURL(s); err == nil {
			t.Errorf("ParseHTTPURL(%q) succeeded", s)
		}
	}
}
