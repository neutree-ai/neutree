package util

import (
	"net/url"
	"strings"

	"github.com/pkg/errors"
)

const (
	SchemeHTTP  = "http"
	SchemeHTTPS = "https"
)

// IsHTTPOrHTTPSURL returns true if s is a valid URL with scheme "http" or "https" and a non-empty hostname.
func IsHTTPOrHTTPSURL(s string) bool {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil {
		return false
	}

	return (u.Scheme == SchemeHTTP || u.Scheme == SchemeHTTPS) && u.Hostname() != ""
}

// ParseHTTPURL parses s and requires an http or https scheme and a host.
func ParseHTTPURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, errors.Wrap(err, "invalid URL")
	}

	if (u.Scheme != SchemeHTTP && u.Scheme != SchemeHTTPS) || u.Host == "" {
		return nil, errors.New("must be an http:// or https:// URL with a host")
	}

	return u, nil
}
