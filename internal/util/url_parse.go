package util

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/pkg/errors"
)

// URLComponents holds the parsed components of a URL
type URLComponents struct {
	Scheme string
	Host   string
	Port   int
	Path   string
}

// ParseURLComponents parses a URL string into its scheme, host, port, and path.
// Defaults port to 443 for HTTPS and 80 for HTTP when not specified.
// Trailing slashes are dropped from the path; an empty path becomes "/".
//
// Errors never quote any part of rawURL, which may embed a credential, so they
// are safe to publish in status and logs.
func ParseURLComponents(rawURL string) (*URLComponents, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New(urlParseFailureReason(err))
	}

	scheme := u.Scheme
	if scheme != SchemeHTTP && scheme != SchemeHTTPS {
		return nil, errors.New("unsupported or missing scheme, expected http or https")
	}

	host := u.Hostname()
	if host == "" {
		return nil, errors.New("missing host")
	}

	port := 443

	if u.Port() != "" {
		p, err := strconv.Atoi(u.Port())
		if err != nil {
			return nil, errors.New("invalid port")
		}

		// Kong's port type stops at 65535.
		if p < 1 || p > 65535 {
			return nil, errors.New("port out of range, expected 1 to 65535")
		}

		port = p
	} else if scheme == SchemeHTTP {
		port = 80
	}

	path := strings.TrimRight(u.Path, "/")
	if path == "" {
		path = "/"
	}

	return &URLComponents{
		Scheme: scheme,
		Host:   host,
		Port:   port,
		Path:   path,
	}, nil
}

// urlParseFailureReason maps a url.Parse error to a fixed description. Both
// url.Error and the error it wraps quote the input: "https://user:secret"
// fails with `invalid port ":secret" after host`.
func urlParseFailureReason(err error) string {
	var (
		urlErr    *url.Error
		escapeErr url.EscapeError
		hostErr   url.InvalidHostError
	)

	switch {
	case errors.As(err, &escapeErr):
		return "invalid percent-encoding"
	case errors.As(err, &hostErr):
		return "invalid character in host"
	case errors.As(err, &urlErr) && strings.HasPrefix(urlErr.Err.Error(), "invalid port "):
		return "invalid port"
	default:
		return "malformed URL"
	}
}
