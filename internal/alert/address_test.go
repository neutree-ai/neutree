package alert

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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
