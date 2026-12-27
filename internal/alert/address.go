package alert

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pkg/errors"

	v1 "github.com/neutree-ai/neutree/api/v1"
)

// blockedAddressError is returned when a webhook connection would reach an
// address the AddressPolicy denies.
type blockedAddressError struct {
	Addr   netip.Addr
	Reason string
}

func (e *blockedAddressError) Error() string {
	return fmt.Sprintf("receiver address %s is not allowed: %s", e.Addr, e.Reason)
}

// defaultBlockReason says why addr can never be a webhook receiver, or "" when
// it can. Private ranges stay allowed: on-premises receivers are often
// adapters on the intranet. An IPv4-mapped IPv6 address counts as its IPv4 one.
func defaultBlockReason(addr netip.Addr) string {
	addr = addr.Unmap()

	switch {
	case addr.IsLoopback():
		return "loopback"
	case addr.IsLinkLocalUnicast():
		return "link-local"
	case addr.IsUnspecified():
		return "unspecified"
	case addr.IsMulticast():
		return "multicast"
	}

	return ""
}

// AddressPolicy decides which resolved addresses webhooks may connect to: the
// default denials, minus Allow, plus Deny. Deny wins over Allow.
type AddressPolicy struct {
	Deny  []netip.Prefix
	Allow []netip.Prefix
}

// ParseAddressPolicy builds a policy from CIDR lists.
func ParseAddressPolicy(deny, allow []string) (*AddressPolicy, error) {
	denyPrefixes, err := parsePrefixes(deny)
	if err != nil {
		return nil, err
	}

	allowPrefixes, err := parsePrefixes(allow)
	if err != nil {
		return nil, err
	}

	return &AddressPolicy{Deny: denyPrefixes, Allow: allowPrefixes}, nil
}

// parsePrefixes parses CIDRs, skipping blank entries.
func parsePrefixes(cidrs []string) ([]netip.Prefix, error) {
	var prefixes []netip.Prefix

	for _, c := range cidrs {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}

		prefix, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, errors.Wrapf(err, "invalid CIDR %q", c)
		}

		prefixes = append(prefixes, prefix.Masked())
	}

	return prefixes, nil
}

// Check returns a *blockedAddressError when addr is denied.
func (p *AddressPolicy) Check(addr netip.Addr) error {
	addr = addr.Unmap()

	for _, prefix := range p.Deny {
		if prefix.Contains(addr) {
			return &blockedAddressError{Addr: addr, Reason: "denied by --alert-webhook-deny-cidrs"}
		}
	}

	reason := defaultBlockReason(addr)
	if reason == "" {
		return nil
	}

	for _, prefix := range p.Allow {
		if prefix.Contains(addr) {
			return nil
		}
	}

	return &blockedAddressError{Addr: addr, Reason: reason}
}

// control checks each address a dial is about to connect to, after name
// resolution, so a hostname or a DNS answer that points at a denied address
// is caught too.
func (p *AddressPolicy) control(_, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return errors.Wrapf(err, "unexpected dial address %q", address)
	}

	return p.Check(addrPort.Addr())
}

// checkHost refuses host when any address it resolves to here is denied. A
// host that does not resolve here passes: a proxy may still resolve it.
func (p *AddressPolicy) checkHost(ctx context.Context, host string) error {
	if addr, err := netip.ParseAddr(host); err == nil {
		return p.Check(addr)
	}

	// Not the webhook's timeout: a slow resolver would leave the request none.
	ctx, cancel := context.WithTimeout(ctx, proxyLookupTimeout)
	defer cancel()

	addrs, err := lookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil
	}

	for _, addr := range addrs {
		if err := p.Check(addr); err != nil {
			return err
		}
	}

	return nil
}

// proxyLookupTimeout bounds the local lookup of a target behind a proxy.
const proxyLookupTimeout = 2 * time.Second

var (
	proxyFromEnvironment = http.ProxyFromEnvironment
	lookupNetIP          = net.DefaultResolver.LookupNetIP
)

// ProxyConfigured reports whether webhooks go through a proxy from the
// environment (HTTP_PROXY, HTTPS_PROXY), where the address check is best effort.
func ProxyConfigured() bool {
	for _, scheme := range []string{"http", "https"} {
		req := &http.Request{URL: &url.URL{Scheme: scheme, Host: "receiver.example"}}
		if u, err := proxyFromEnvironment(req); err == nil && u != nil {
			return true
		}
	}

	return false
}

// newWebhookClient returns the client deliveries use. Redirects are not
// followed: a redirected POST would be replayed as a GET. Every connection is
// checked against policy (nil means the default denials only). Through a
// proxy the connection only reaches the proxy, so the target host is resolved
// and checked before the request is sent to it.
func newWebhookClient(policy *AddressPolicy, tlsConfig *tls.Config) *http.Client {
	if policy == nil {
		policy = &AddressPolicy{}
	}

	dialer := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   policy.control,
	}

	transport := http.DefaultTransport.(*http.Transport).Clone() //nolint:errcheck
	transport.DialContext = dialer.DialContext
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		proxyURL, err := proxyFromEnvironment(req)
		if err != nil || proxyURL == nil {
			return proxyURL, err
		}

		if err := policy.checkHost(req.Context(), req.URL.Hostname()); err != nil {
			return nil, err
		}

		return proxyURL, nil
	}
	transport.TLSClientConfig = tlsConfig

	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// maxWebhookClients bounds the cache; each edited ca_cert adds an entry.
const maxWebhookClients = 64

type webhookTLSKey struct {
	caSum    [sha256.Size]byte
	insecure bool
}

// WebhookClients hands out one client per distinct TLS setting of the
// receivers, so receivers without TLS options share a connection pool.
type WebhookClients struct {
	policy *AddressPolicy

	mu      sync.Mutex
	clients map[webhookTLSKey]*http.Client
}

func NewWebhookClients(policy *AddressPolicy) *WebhookClients {
	return &WebhookClients{policy: policy, clients: map[webhookTLSKey]*http.Client{}}
}

// For returns the client for hook's ca_cert and insecure_skip_verify.
func (w *WebhookClients) For(hook *v1.AlertReceiverWebhookSpec) (*http.Client, error) {
	var key webhookTLSKey

	if hook != nil {
		switch {
		case hook.InsecureSkipVerify:
			key.insecure = true
		case strings.TrimSpace(hook.CACert) != "":
			key.caSum = sha256.Sum256([]byte(hook.CACert))
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if client, ok := w.clients[key]; ok {
		return client, nil
	}

	var tlsConfig *tls.Config

	if key != (webhookTLSKey{}) {
		var err error

		if tlsConfig, err = webhookTLSConfig(hook); err != nil {
			return nil, err
		}
	}

	if len(w.clients) >= maxWebhookClients {
		for k, c := range w.clients {
			c.CloseIdleConnections()
			delete(w.clients, k)
		}
	}

	client := newWebhookClient(w.policy, tlsConfig)
	w.clients[key] = client

	return client, nil
}

func webhookTLSConfig(hook *v1.AlertReceiverWebhookSpec) (*tls.Config, error) {
	if hook.InsecureSkipVerify {
		return &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, nil //nolint:gosec // the receiver asked for it
	}

	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}

	if !pool.AppendCertsFromPEM([]byte(hook.CACert)) {
		return nil, errors.New("spec.webhook.ca_cert holds no PEM certificate")
	}

	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}, nil
}
