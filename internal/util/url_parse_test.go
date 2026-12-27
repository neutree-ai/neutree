package util

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseURLComponents(t *testing.T) {
	tests := []struct {
		name    string
		rawURL  string
		want    *URLComponents
		wantErr bool
	}{
		{
			name:   "https default port",
			rawURL: "https://api.openai.com",
			want:   &URLComponents{Scheme: "https", Host: "api.openai.com", Port: 443, Path: "/"},
		},
		{
			name:   "http default port",
			rawURL: "http://localhost",
			want:   &URLComponents{Scheme: "http", Host: "localhost", Port: 80, Path: "/"},
		},
		{
			name:   "explicit port",
			rawURL: "https://example.com:8443/v1",
			want:   &URLComponents{Scheme: "https", Host: "example.com", Port: 8443, Path: "/v1"},
		},
		{
			name:   "url with path",
			rawURL: "https://api.example.com/v1/chat",
			want:   &URLComponents{Scheme: "https", Host: "api.example.com", Port: 443, Path: "/v1/chat"},
		},
		{
			name:   "url without path defaults to /",
			rawURL: "https://api.example.com",
			want:   &URLComponents{Scheme: "https", Host: "api.example.com", Port: 443, Path: "/"},
		},
		{
			name:   "trailing slash is dropped",
			rawURL: "https://api.example.com/v1/",
			want:   &URLComponents{Scheme: "https", Host: "api.example.com", Port: 443, Path: "/v1"},
		},
		{
			name:   "repeated trailing slashes are dropped",
			rawURL: "https://api.example.com/v1//",
			want:   &URLComponents{Scheme: "https", Host: "api.example.com", Port: 443, Path: "/v1"},
		},
		{
			name:   "root path is kept",
			rawURL: "https://api.example.com/",
			want:   &URLComponents{Scheme: "https", Host: "api.example.com", Port: 443, Path: "/"},
		},
		{
			name:   "repeated root slashes collapse to /",
			rawURL: "https://api.example.com//",
			want:   &URLComponents{Scheme: "https", Host: "api.example.com", Port: 443, Path: "/"},
		},
		{
			name:   "max port",
			rawURL: "https://example.com:65535",
			want:   &URLComponents{Scheme: "https", Host: "example.com", Port: 65535, Path: "/"},
		},
		{
			name:    "port above range",
			rawURL:  "https://example.com:65536",
			wantErr: true,
		},
		{
			name:    "port zero",
			rawURL:  "https://example.com:0",
			wantErr: true,
		},
		{
			name:    "missing scheme",
			rawURL:  "api.openai.com",
			wantErr: true,
		},
		{
			name:    "unsupported scheme",
			rawURL:  "ftp://example.com",
			wantErr: true,
		},
		{
			name:    "empty host",
			rawURL:  "https://",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseURLComponents(tt.rawURL)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestParseURLComponentsErrorOmitsURL(t *testing.T) {
	tests := []struct {
		name    string
		rawURL  string
		wantErr string
	}{
		{"missing scheme name", "://u:MARK@h.example/v1?k=MARK#MARK", "malformed URL"},
		{"bad escape", "https://u:MARK@h.example/%zz?k=MARK#MARK", "invalid percent-encoding"},
		{"bad host character", "https://u:MARK@h MARK.example/v1", "invalid character in host"},
		{"bad port", "https://u:MARK@h.example:80a/v1?k=MARK#MARK", "invalid port"},
		{"password read as port", "https://u:MARK", "invalid port"},
		{"control character", "https://h.example/v1?k=MARK\n", "malformed URL"},
		{"unsupported scheme", "ftp://u:MARK@h.example/v1?k=MARK#MARK", "unsupported or missing scheme, expected http or https"},
		{"no scheme", "u:MARK@h.example/v1", "unsupported or missing scheme, expected http or https"},
		{"missing host", "https://u:MARK@/v1?k=MARK#MARK", "missing host"},
		{"port out of range", "https://u:MARK@h.example:65536/v1?k=MARK#MARK", "port out of range, expected 1 to 65535"},
		{"port overflows int", "https://u:99999999999999999999", "invalid port"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseURLComponents(tt.rawURL)
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}
