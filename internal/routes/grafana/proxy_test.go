package grafana

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/routes"
)

func TestSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		url     string
		origin  string
		allowed bool
	}{
		{name: "HTTP", url: "http://neutree.example.com:3000", origin: "http://neutree.example.com:3000", allowed: true},
		{name: "HTTPS default port", url: "https://neutree.example.com:443", origin: "https://NEUTREE.example.com", allowed: true},
		{name: "wrong scheme", url: "https://neutree.example.com", origin: "http://neutree.example.com"},
		{name: "wrong port", url: "http://neutree.example.com:3000", origin: "http://neutree.example.com:3001"},
		{name: "null origin", url: "https://neutree.example.com", origin: "null"},
		{name: "path is not an origin", url: "https://neutree.example.com", origin: "https://neutree.example.com/path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.url+ProxyPath+"/", nil)
			req.Header.Set("Origin", tc.origin)
			assert.Equal(t, tc.allowed, sameOrigin(req))
		})
	}
}

func TestNewProxyWithoutUsableUpstream(t *testing.T) {
	for _, tc := range []struct {
		name, upstream string
		rejected       bool
	}{
		{"not configured", "", false},
		{"unsupported scheme", "ftp://grafana:3000", false},
		{"missing slash", "http:/grafana:3000", false},
		{"invalid escape", "http://grafana/%zz", false},
		{"no host", "http:///metrics", true},
		{"credentials", "https://user:secret@grafana/", true},
		{"query", "https://grafana/?key=secret", true},
		{"fragment", "https://grafana/#fragment", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, err := NewProxy(tc.upstream)
			if tc.rejected {
				require.Error(t, err)
				assert.NotContains(t, err.Error(), tc.upstream)
			} else {
				require.NoError(t, err)
			}
			assert.Nil(t, proxy)
		})
	}
}

func TestProxyDashboardQuery(t *testing.T) {
	privateHeaders := http.Header{
		"Authorization":            {"Bearer neutree-token"},
		"X-Webauth-User":           {"admin"},
		"X-Auth-Request-User":      {"admin"},
		"X-Forwarded-Access-Token": {"untrusted-token"},
		"Proxy-Authorization":      {"Basic secret"},
	}
	const payload = `{"queries":[{"refId":"A","datasource":{"uid":"neutree-cluster"},"expr":"up"}],"from":"1700000000000","to":"1700000300000"}`
	upstream := httptest.NewUnstartedServer(nil)
	upstream.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "/metrics/api/v1/grafana/api/ds/query?ds_type=prometheus&requestId=Q100", r.RequestURI)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, upstream.Listener.Addr().String(), r.Host)
		assert.Equal(t, "203.0.113.10", r.Header.Get("X-Forwarded-For"))
		assert.Equal(t, "example.com", r.Header.Get("X-Forwarded-Host"))
		assert.Equal(t, "https", r.Header.Get("X-Forwarded-Proto"))
		assert.Equal(t, upstream.URL, r.Header.Get("Origin"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		for name := range privateHeaders {
			assert.Empty(t, r.Header.Get(name), name)
		}
		assert.Equal(t, "grafana_session=grafana-token", r.Header.Get("Cookie"))
		assert.Equal(t, payload, string(data))
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"query unavailable"}`))
	})
	upstream.Start()
	defer upstream.Close()
	router := gin.New()
	routes.ConfigureEngine(router)
	proxy, err := NewProxy(upstream.URL + "/metrics/")
	require.NoError(t, err)
	RegisterRoutes(router.Group("/api/v1"), proxy)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		ProxyPath+"/api/ds/query?ds_type=prometheus&requestId=Q100", strings.NewReader(payload))
	req.Host = "example.com"
	req.RemoteAddr = "203.0.113.10:54321"
	req.Header = privateHeaders.Clone()
	req.Header.Set("X-Forwarded-For", "198.51.100.23")
	req.Header.Set("X-Forwarded-Host", "untrusted.example.com")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://"+req.Host)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Cookie", "gateway_session=secret; grafana_session=grafana-token")
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req)
	assert.Equal(t, http.StatusServiceUnavailable, res.Code)
	assert.Equal(t, "application/problem+json", res.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"error":"query unavailable"}`, res.Body.String())
}

func TestProxyOAuthCookies(t *testing.T) {
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	proxy, err := NewProxy("https://grafana.example.com/metrics")
	require.NoError(t, err)
	login := httptest.NewRecorder()
	login.Header().Set("Location", "https://idp.example.com/authorize?state=abc")
	http.SetCookie(login, &http.Cookie{Name: "oauth_state", Value: "abc", Path: ProxyPath + "/", Domain: "grafana.example.com", HttpOnly: true})
	http.SetCookie(login, &http.Cookie{Name: "oauth_code_verifier", Value: verifier, Path: ProxyPath + "/", HttpOnly: true})
	http.SetCookie(login, &http.Cookie{Name: "neutree_oidc_state", Value: "untrusted", Path: "/"})
	login.WriteHeader(http.StatusFound)
	res := login.Result()
	require.NoError(t, proxy.ModifyResponse(res))
	assert.Equal(t, "https://idp.example.com/authorize?state=abc", res.Header.Get("Location"))
	callback := httptest.NewRequest(http.MethodGet, ProxyPath+"/login/generic_oauth?code=code&state=abc", nil)
	cookies := res.Cookies()
	require.Len(t, cookies, 2)
	for _, cookie := range cookies {
		assert.Empty(t, cookie.Domain)
		assert.Equal(t, ProxyPath+"/", cookie.Path)
		assert.True(t, cookie.HttpOnly)
		callback.AddCookie(cookie)
	}
	out := callback.Clone(t.Context())
	proxy.Rewrite(&httputil.ProxyRequest{In: callback, Out: out})
	assert.ElementsMatch(t, []string{"oauth_state=abc", "oauth_code_verifier=" + verifier}, strings.Split(out.Header.Get("Cookie"), "; "))
}

func TestProxyLocation(t *testing.T) {
	proxy, err := NewProxy("https://grafana.example.com/metrics")
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		location string
		want     string
	}{
		{"root relative", "/login?redirect=dashboard", ProxyPath + "/login?redirect=dashboard"},
		{"escaped dashboard link", "/metrics/d/abc/a%2Fb?orgId=1#panel", ProxyPath + "/d/abc/a%2Fb?orgId=1#panel"},
		{"existing proxy path", ProxyPath + "/login", ProxyPath + "/login"},
		{"absolute upstream", "https://grafana.example.com/metrics/api/v1/grafana/login", ProxyPath + "/login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := &http.Response{StatusCode: http.StatusFound, Header: http.Header{"Location": {tc.location}}}
			require.NoError(t, proxy.ModifyResponse(res))
			assert.Equal(t, tc.want, res.Header.Get("Location"))
		})
	}
}

func TestProxyRequestBoundaries(t *testing.T) {
	upstream := httptest.NewServer(http.NotFoundHandler())
	upstream.Close()
	router := gin.New()
	routes.ConfigureEngine(router)
	proxy, err := NewProxy(upstream.URL)
	require.NoError(t, err)
	RegisterRoutes(router.Group("/api/v1"), proxy)
	for _, tc := range []struct {
		method, path, origin string
		code                 int
	}{
		{http.MethodGet, ProxyPath + "?orgId=1", "", http.StatusPermanentRedirect},
		{http.MethodGet, ProxyPath + "/api/health", "", http.StatusBadGateway},
		{http.MethodGet, ProxyPath + "/%2e%2e/system/info", "", http.StatusBadRequest},
		{http.MethodPost, ProxyPath + "/api/ds/query", upstream.URL, http.StatusForbidden},
	} {
		t.Run(tc.path, func(t *testing.T) {
			res := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			router.ServeHTTP(res, req)
			assert.Equal(t, tc.code, res.Code)
			if tc.code == http.StatusPermanentRedirect {
				assert.Equal(t, ProxyPath+"/?orgId=1", res.Header().Get("Location"))
			}
		})
	}
}
