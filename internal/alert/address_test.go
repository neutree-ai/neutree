package alert

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

func TestDefaultBlockReason(t *testing.T) {
	blocked := map[string]string{
		"127.0.0.1":              "loopback",
		"127.255.0.9":            "loopback",
		"::1":                    "loopback",
		"169.254.169.254":        "link-local",
		"169.254.0.1":            "link-local",
		"fe80::1":                "link-local",
		"0.0.0.0":                "unspecified",
		"::":                     "unspecified",
		"224.0.0.1":              "multicast",
		"239.255.255.250":        "multicast",
		"ff02::1":                "multicast",
		"::ffff:127.0.0.1":       "loopback",
		"::ffff:169.254.169.254": "link-local",
		"::ffff:0.0.0.0":         "unspecified",
		"::ffff:224.0.0.1":       "multicast",
	}

	for addr, want := range blocked {
		assert.Equal(t, want, defaultBlockReason(netip.MustParseAddr(addr)), addr)
	}

	// Private ranges are where on-premises receivers usually live.
	for _, addr := range []string{
		"10.0.0.1", "172.16.5.4", "192.168.1.20", "192.168.1.30", "100.64.0.1", "8.8.8.8",
		"fd00::1", "2001:db8::1", "::ffff:192.168.1.10",
	} {
		assert.Empty(t, defaultBlockReason(netip.MustParseAddr(addr)), addr)
	}
}

func TestAddressPolicy(t *testing.T) {
	_, err := ParseAddressPolicy([]string{"10.0.0.0/33"}, nil)
	require.Error(t, err)

	p, err := ParseAddressPolicy([]string{"10.20.0.0/16", " "}, []string{"127.0.0.1/32", "10.20.1.0/24"})
	require.NoError(t, err)

	assert.NoError(t, p.Check(netip.MustParseAddr("127.0.0.1")), "allowed past the default")
	assert.NoError(t, p.Check(netip.MustParseAddr("::ffff:127.0.0.1")), "the mapped form follows its IPv4 rule")
	assert.Error(t, p.Check(netip.MustParseAddr("127.0.0.2")), "the rest of loopback stays denied")
	assert.Error(t, p.Check(netip.MustParseAddr("10.20.1.5")), "an extra denial wins over an allowance")
	assert.Error(t, p.Check(netip.MustParseAddr("::ffff:10.20.3.4")))
	assert.NoError(t, p.Check(netip.MustParseAddr("10.21.0.1")))

	defaults := &AddressPolicy{}
	assert.NoError(t, defaults.Check(netip.MustParseAddr("192.168.1.20")))

	var blocked *blockedAddressError
	require.ErrorAs(t, defaults.Check(netip.MustParseAddr("169.254.169.254")), &blocked)
	assert.Equal(t, "link-local", blocked.Reason)
}

// A hostname is checked on the address it resolves to, when connecting.
func TestWebhookClientBlocksResolvedLoopback(t *testing.T) {
	addrs, err := net.DefaultResolver.LookupHost(context.Background(), "localhost")
	if err != nil || len(addrs) == 0 {
		t.Skip("localhost does not resolve here")
	}

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	require.NoError(t, err)

	n := testNotification(t, EventFiring)
	n.Webhook = &v1.AlertReceiverWebhookSpec{URL: "http://localhost:" + port + "/hook"}

	outcome, err := Deliver(context.Background(), newWebhookClient(nil, nil), n, "", time.Now())
	assert.Equal(t, Dead, outcome, "retrying cannot help")

	var blocked *blockedAddressError
	require.ErrorAs(t, err, &blocked)
	assert.True(t, blocked.Addr.IsLoopback())
	assert.Contains(t, err.Error(), "is not allowed: loopback")
	assert.Zero(t, hits)

	// An operator allowance lets a local test receiver through.
	allow, err := ParseAddressPolicy(nil, []string{"127.0.0.0/8", "::1/128"})
	require.NoError(t, err)

	outcome, err = Deliver(context.Background(), newWebhookClient(allow, nil), n, "", time.Now())
	require.NoError(t, err)
	assert.Equal(t, Delivered, outcome)
	assert.Equal(t, 1, hits)
}

// With a proxy the dial only reaches the proxy, so the target host is checked
// before the request goes to it; a host that does not resolve here is left to
// the proxy.
func TestWebhookClientChecksTheTargetBehindAProxy(t *testing.T) {
	var proxied []string

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied = append(proxied, r.URL.Host)
	}))
	defer proxy.Close()

	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)

	origProxy, origLookup := proxyFromEnvironment, lookupNetIP
	proxyFromEnvironment = func(*http.Request) (*url.URL, error) { return proxyURL, nil }
	lookupNetIP = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		if host == "metadata.test" {
			return []netip.Addr{netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("169.254.169.254")}, nil
		}

		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}

	t.Cleanup(func() { proxyFromEnvironment, lookupNetIP = origProxy, origLookup })

	// The proxy itself listens on loopback.
	client := newWebhookClient(&AddressPolicy{Allow: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}, nil)

	post := func(target string) error {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, target, nil)
		require.NoError(t, err)

		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}

		return err
	}

	var blocked *blockedAddressError

	for _, target := range []string{"http://169.254.169.254/latest", "http://[::1]:8080/", "http://metadata.test/latest"} {
		err := post(target)
		require.ErrorAs(t, err, &blocked, target)
	}

	require.NoError(t, post("http://192.0.2.10/hook"))
	require.NoError(t, post("http://no-such-host.invalid/hook"))
	assert.Equal(t, []string{"192.0.2.10", "no-such-host.invalid"}, proxied)
	assert.True(t, ProxyConfigured())
}

// The lookup behind a proxy has its own short timeout, not the webhook's, so a
// slow resolver leaves most of the timeout to the request.
func TestCheckHostLookupHasItsOwnTimeout(t *testing.T) {
	var deadline time.Time

	origLookup := lookupNetIP
	lookupNetIP = func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		deadline, _ = ctx.Deadline()
		return nil, ctx.Err()
	}

	t.Cleanup(func() { lookupNetIP = origLookup })

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	start := time.Now()
	require.NoError(t, (&AddressPolicy{}).checkHost(ctx, "receiver.test"), "a failed lookup is left to the proxy")
	assert.WithinDuration(t, start.Add(proxyLookupTimeout), deadline, time.Second)
}
