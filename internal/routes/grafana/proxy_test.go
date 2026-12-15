package grafana

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/neutree-ai/neutree/internal/routes"
)

func TestSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		name      string
		url       string
		origin    string
		forwarded string
		allowed   bool
	}{
		{name: "no origin", url: "http://neutree.example.com", allowed: true},
		{name: "HTTP", url: "http://neutree.example.com:3000", origin: "http://neutree.example.com:3000", allowed: true},
		{name: "HTTPS default port", url: "https://neutree.example.com:443", origin: "https://NEUTREE.example.com", allowed: true},
		{name: "TLS termination", url: "http://neutree.example.com", origin: "https://neutree.example.com", forwarded: "https", allowed: true},
		{name: "wrong scheme", url: "https://neutree.example.com", origin: "http://neutree.example.com"},
		{name: "wrong port", url: "http://neutree.example.com:3000", origin: "http://neutree.example.com:3001"},
		{name: "null origin", url: "https://neutree.example.com", origin: "null"},
		{name: "path is not an origin", url: "https://neutree.example.com", origin: "https://neutree.example.com/path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.url+ProxyPath+"/", nil)
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("X-Forwarded-Proto", tc.forwarded)
			assert.Equal(t, tc.allowed, sameOrigin(req))
		})
	}
}

func TestParseUpstreamURL(t *testing.T) {
	for _, tc := range []struct {
		url   string
		valid bool
	}{
		{"http://grafana:3000/metrics", true},
		{"https://grafana.example.com/", true},
		{"file:///etc/passwd", false},
		{"http://user:password@grafana/", false},
		{"http://grafana/?target=other", false},
		{"http://grafana/#fragment", false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			_, err := ParseUpstreamURL(tc.url)
			assert.Equal(t, tc.valid, err == nil)
		})
	}
}

func TestProxyHTTPForwarding(t *testing.T) {
	payload := `{"queries":[{"refId":"A","datasource":{"uid":"neutree-cluster"},"expr":"up"}],"from":"1700000000000","to":"1700000300000"}`
	verifier := "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	type receivedRequest struct {
		request *http.Request
		body    string
	}
	received := make(chan receivedRequest, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		received <- receivedRequest{request: r.Clone(r.Context()), body: string(data)}
		w.Header().Set("Content-Type", "application/problem+json")
		http.SetCookie(w, &http.Cookie{Name: "grafana_session", Value: "session", Path: "/metrics", Domain: "upstream.example.com", HttpOnly: true})
		http.SetCookie(w, &http.Cookie{Name: "oauth_code_verifier", Value: verifier, Path: "/metrics", HttpOnly: true})
		http.SetCookie(w, &http.Cookie{Name: "neutree_oidc_state", Value: "untrusted", Path: "/"})
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"query unavailable"}`))
	}))
	defer upstream.Close()
	router := gin.New()
	routes.ConfigureEngine(router)
	require.NoError(t, RegisterRoutes(router.Group("/api/v1"), upstream.URL+"/metrics/"))
	req := httptest.NewRequest(http.MethodPost, ProxyPath+"/api/ds/query?ds_type=prometheus&requestId=Q100", strings.NewReader(payload))
	req.RemoteAddr = "203.0.113.10:54321"
	req.Header.Set("Authorization", "Bearer neutree-token")
	req.Header.Set("X-WEBAUTH-USER", "admin")
	req.Header.Set("X-Forwarded-Access-Token", "untrusted-token")
	req.Header.Set("X-Forwarded-Authorization", "Bearer untrusted-token")
	req.Header.Set("X-Forwarded-Email", "untrusted@example.com")
	req.Header.Set("X-Forwarded-For", "198.51.100.23")
	req.Header.Set("X-Forwarded-Host", "untrusted.example.com")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://"+req.Host)
	req.Header.Set("X-Forwarded-Proto", "https")
	req.AddCookie(&http.Cookie{Name: "neutree_oidc_state", Value: "secret"})
	req.AddCookie(&http.Cookie{Name: "grafana_session", Value: "grafana-token"})
	req.AddCookie(&http.Cookie{Name: "oauth_code_verifier", Value: verifier})
	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()
	res := httptest.NewRecorder()
	router.ServeHTTP(res, req.WithContext(ctx))
	var got receivedRequest
	select {
	case got = <-received:
	case <-ctx.Done():
		t.Fatal("upstream did not receive the proxied request")
	}
	request := got.request
	assert.Equal(t, "/metrics/api/ds/query?ds_type=prometheus&requestId=Q100", request.RequestURI)
	assert.Equal(t, http.MethodPost, request.Method)
	assert.Equal(t, strings.TrimPrefix(upstream.URL, "http://"), request.Host)
	assert.Equal(t, "203.0.113.10", request.Header.Get("X-Forwarded-For"))
	assert.Equal(t, req.Host, request.Header.Get("X-Forwarded-Host"))
	assert.Equal(t, "https", request.Header.Get("X-Forwarded-Proto"))
	assert.Equal(t, upstream.URL, request.Header.Get("Origin"))
	assert.Equal(t, "application/json", request.Header.Get("Content-Type"))
	assert.Empty(t, request.Header.Get("Authorization"))
	assert.Empty(t, request.Header.Get("X-WEBAUTH-USER"))
	assert.Empty(t, request.Header.Get("X-Forwarded-Access-Token"))
	assert.Empty(t, request.Header.Get("X-Forwarded-Authorization"))
	assert.Empty(t, request.Header.Get("X-Forwarded-Email"))
	assert.Equal(t, "grafana_session=grafana-token; oauth_code_verifier="+verifier, request.Header.Get("Cookie"))
	assert.Equal(t, payload, got.body)
	assert.Equal(t, http.StatusServiceUnavailable, res.Code)
	assert.Equal(t, "application/problem+json", res.Header().Get("Content-Type"))
	assert.JSONEq(t, `{"error":"query unavailable"}`, res.Body.String())
	cookies := res.Result().Cookies()
	require.Len(t, cookies, 2)
	assert.Equal(t, "grafana_session", cookies[0].Name)
	assert.Empty(t, cookies[0].Domain)
	assert.Equal(t, ProxyPath+"/", cookies[0].Path)
	assert.True(t, cookies[0].HttpOnly)
	assert.Equal(t, "oauth_code_verifier", cookies[1].Name)
	assert.Equal(t, verifier, cookies[1].Value)
}

func TestProxyRedirects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		location string
		want     string
	}{
		{"root relative", "/login?redirect=dashboard", ProxyPath + "/login?redirect=dashboard"},
		{"upstream subpath", "/metrics/login", ProxyPath + "/login"},
		{"existing proxy path", ProxyPath + "/login", ProxyPath + "/login"},
		{"absolute upstream", "upstream", ProxyPath + "/login"},
		{"external identity provider", "https://idp.example.com/login", "https://idp.example.com/login"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var upstream *httptest.Server
			upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				location := tc.location
				if location == "upstream" {
					location = upstream.URL + "/metrics/login"
				}
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusFound)
			}))
			defer upstream.Close()
			router := gin.New()
			require.NoError(t, RegisterRoutes(router.Group("/api/v1"), upstream.URL+"/metrics"))
			res := httptest.NewRecorder()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, ProxyPath+"/", nil).WithContext(ctx))
			assert.Equal(t, http.StatusFound, res.Code)
			assert.Equal(t, tc.want, res.Header().Get("Location"))
		})
	}
}

func TestProxyRequestBoundaries(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	upstream.Close()
	router := gin.New()
	routes.ConfigureEngine(router)
	require.NoError(t, RegisterRoutes(router.Group("/api/v1"), upstream.URL))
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
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest(tc.method, tc.path, nil).WithContext(ctx)
			req.Header.Set("Origin", tc.origin)
			router.ServeHTTP(res, req)
			assert.Equal(t, tc.code, res.Code)
			if tc.code == http.StatusPermanentRedirect {
				assert.Equal(t, ProxyPath+"/?orgId=1", res.Header().Get("Location"))
			}
		})
	}
}
