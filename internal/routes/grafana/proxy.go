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

// ParseUpstreamURL accepts a fixed Grafana base URL, never a request-selected target.
func ParseUpstreamURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid Grafana URL: %w", err)
	}

	if (u.Scheme != httpScheme && u.Scheme != httpsScheme) || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return nil, errors.New("Grafana URL must be an http(s) URL without credentials, query or fragment")
	}

	return u, nil
}

// RegisterRoutes intentionally leaves the entire proxy outside Neutree authentication.
// Grafana continues to enforce its own anonymous-access and login configuration.
func RegisterRoutes(group *gin.RouterGroup, upstream string) error {
	if upstream == "" {
		return nil
	}

	target, err := ParseUpstreamURL(upstream)
	if err != nil {
		return err
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.URL.Path = strings.TrimRight(target.Path, "/") + strings.TrimPrefix(r.In.URL.Path, ProxyPath)
			r.Out.URL.RawPath = strings.TrimRight(target.EscapedPath(), "/") + strings.TrimPrefix(r.In.URL.EscapedPath(), ProxyPath)
			// Grafana checks Origin against Host; translate only after validating the public origin.
			if r.In.Header.Get("Origin") != "" {
				r.Out.Header.Set("Origin", target.Scheme+"://"+target.Host)
			}
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Proxy-Authorization")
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
				u, err := url.Parse(location)
				if err != nil {
					return fmt.Errorf("invalid Grafana redirect: %w", err)
				}
				if (!u.IsAbs() && u.Host == "" && strings.HasPrefix(u.Path, "/")) ||
					(u.Host == target.Host && (u.Scheme == "" || u.Scheme == target.Scheme)) {
					u.Scheme, u.Host = "", ""
					u.Path = proxyPath(u.Path, target.Path)
					u.RawPath = ""
					res.Header.Set("Location", u.String())
				}
			}
			cookies := res.Cookies()
			res.Header.Del("Set-Cookie")
			for _, cookie := range cookies {
				if !grafanaCookie(cookie.Name) {
					continue
				}
				cookie.Domain = ""
				cookie.Path = proxyPath(cookie.Path, target.Path)
				res.Header.Add("Set-Cookie", cookie.String())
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
	}
	grafana := group.Group("/grafana")
	grafana.Any("", func(c *gin.Context) {
		u := *c.Request.URL
		u.Path += "/"
		c.Redirect(http.StatusPermanentRedirect, u.String())
	})
	grafana.Any("/*path", func(c *gin.Context) {
		if !sameOrigin(c.Request) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "origin not allowed"})
			return
		}

		// Reject traversal before Grafana or an ingress can normalize it outside the base path.
		for _, segment := range strings.Split(strings.TrimPrefix(c.Request.URL.Path, ProxyPath), "/") {
			if segment == "." || segment == ".." {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
		}

		proxy.ServeHTTP(c.Writer, c.Request)
	})

	return nil
}

func sameOrigin(r *http.Request) bool {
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

func proxyPath(value, upstreamPath string) string {
	if value == ProxyPath || strings.HasPrefix(value, ProxyPath+"/") {
		return value
	}

	base := strings.TrimRight(upstreamPath, "/")
	if base != "" && (value == base || strings.HasPrefix(value, base+"/")) {
		value = strings.TrimPrefix(value, base)
	}

	return ProxyPath + "/" + strings.TrimLeft(value, "/")
}
