package grafana

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"k8s.io/klog/v2"
)

const (
	ProxyPath   = "/api/v1/grafana"
	httpScheme  = "http"
	httpsScheme = "https"
)

// NewProxy returns nil when monitoring is disabled or the optional URL cannot be parsed.
func NewProxy(upstream string) (*httputil.ReverseProxy, error) {
	if upstream == "" {
		return nil, nil
	}

	target, err := url.Parse(upstream)
	if err != nil || (!strings.HasPrefix(upstream, "http://") && !strings.HasPrefix(upstream, "https://")) {
		klog.Warning("Ignoring invalid Grafana URL: expected an HTTP(S) address")

		return nil, nil
	}

	if target.Hostname() == "" || target.User != nil || target.RawQuery != "" || target.ForceQuery || target.Fragment != "" {
		return nil, errors.New("Grafana upstream requires a host and must not contain credentials, query or fragment")
	}

	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			// Grafana checks Origin against Host, so translate only a validated browser origin.
			if r.In.Header.Get("Origin") != "" {
				r.Out.Header.Set("Origin", target.Scheme+"://"+target.Host)
			}
			r.Out.Header.Del("Authorization")
			for name := range r.Out.Header {
				lower := strings.ToLower(name)
				if strings.HasPrefix(lower, "x-webauth-") || strings.HasPrefix(lower, "x-auth-request-") ||
					strings.HasPrefix(lower, "x-forwarded-") {
					delete(r.Out.Header, name)
				}
			}
			r.SetXForwarded()
			r.Out.Header.Set("X-Forwarded-Proto", publicScheme(r.In))
			r.Out.Header.Del("Cookie")
			for _, cookie := range r.In.Cookies() {
				if grafanaCookie(cookie.Name) {
					r.Out.AddCookie(cookie)
				}
			}
		},
		ModifyResponse: func(res *http.Response) error {
			if location := res.Header.Get("Location"); location != "" {
				redirect, err := proxyLocation(location, target)
				if err != nil {
					return err
				}
				res.Header.Set("Location", redirect)
			}
			cookies := res.Cookies()
			res.Header.Del("Set-Cookie")
			for _, cookie := range cookies {
				if grafanaCookie(cookie.Name) {
					cookie.Domain = ""
					cookie.Path = proxyPath(cookie.Path, target.Path)
					res.Header.Add("Set-Cookie", cookie.String())
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			status := http.StatusBadGateway
			var timeout net.Error
			if errors.As(err, &timeout) && timeout.Timeout() {
				status = http.StatusGatewayTimeout
			}
			klog.Errorf("Grafana proxy to %s failed: %v", target.Host, err)
			http.Error(w, http.StatusText(status), status)
		},
	}, nil
}

// RegisterRoutes leaves authentication to Grafana, including anonymous Viewer access.
func RegisterRoutes(group *gin.RouterGroup, proxy *httputil.ReverseProxy) {
	grafana := group.Group("/grafana")
	grafana.Any("", func(c *gin.Context) {
		u := url.URL{Path: ProxyPath + "/", RawQuery: c.Request.URL.RawQuery}
		c.Redirect(http.StatusPermanentRedirect, u.String())
	})
	grafana.Any("/*path", func(c *gin.Context) {
		if !sameOrigin(c.Request) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "origin not allowed"})
			return
		}
		// Check the decoded path before any upstream normalizes it outside its base.
		for _, segment := range strings.Split(c.Request.URL.Path, "/") {
			if segment == "." || segment == ".." {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
		}

		proxy.ServeHTTP(c.Writer, c.Request)
	})
}

func proxyLocation(location string, target *url.URL) (string, error) {
	u, err := url.Parse(location)
	if err != nil {
		return "", fmt.Errorf("invalid Grafana redirect: %w", err)
	}

	rootRelative := u.Scheme == "" && u.Host == "" && strings.HasPrefix(u.Path, "/")
	upstream := strings.EqualFold(u.Host, target.Host) && (u.Scheme == "" || u.Scheme == target.Scheme)

	if !rootRelative && !upstream {
		return location, nil
	}

	u.Scheme, u.Host, u.User = "", "", nil
	u.RawPath = proxyPath(u.EscapedPath(), target.EscapedPath())
	u.Path = proxyPath(u.Path, target.Path)

	return u.String(), nil
}

func sameOrigin(r *http.Request) bool {
	if len(r.Header.Values("Origin")) > 1 {
		return false
	}

	raw := r.Header.Get("Origin")
	if raw == "" {
		return true
	}

	origin, err := url.Parse(raw)
	if err != nil || origin.Host == "" || origin.User != nil || origin.Path != "" ||
		origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" {
		return false
	}

	scheme := publicScheme(r)
	port := ":80"

	if scheme == httpsScheme {
		port = ":443"
	}

	return strings.EqualFold(origin.Scheme, scheme) &&
		strings.EqualFold(strings.TrimSuffix(origin.Host, port), strings.TrimSuffix(r.Host, port))
}

func publicScheme(r *http.Request) string {
	// A TLS-terminating ingress must overwrite this header on incoming traffic.
	if proto := r.Header.Get("X-Forwarded-Proto"); proto == httpsScheme || proto == httpScheme {
		return proto
	}

	if r.TLS != nil {
		return httpsScheme
	}

	return httpScheme
}

// Only Grafana's standard cookies may cross from the shared UI origin to its upstream.
func grafanaCookie(name string) bool {
	return strings.HasPrefix(name, "grafana_") || name == "redirect_to" || name == "oauth_state" || name == "oauth_code_verifier"
}

func hasPathPrefix(value, prefix string) bool {
	return value == prefix || strings.HasPrefix(value, prefix+"/")
}

func proxyPath(value, upstreamPath string) string {
	base := strings.TrimRight(upstreamPath, "/")
	if base != "" && hasPathPrefix(value, base) && !hasPathPrefix(value, ProxyPath) {
		value = strings.TrimPrefix(value, base)
	}

	if hasPathPrefix(value, ProxyPath) {
		return value
	}

	return ProxyPath + "/" + strings.TrimLeft(value, "/")
}
