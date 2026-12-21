package alert

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/netip"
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

// NewWebhookClient returns the client deliveries use. Redirects are not
// followed: a redirected POST would be replayed as a GET. Every connection is
// checked against policy (nil means the default denials only). With a proxy
// configured in the environment, the check applies to the proxy's address.
func NewWebhookClient(policy *AddressPolicy) *http.Client {
	return newWebhookClient(policy, nil)
}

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

		if tlsConfig, err = webhookTLSConfig(hook, key.insecure); err != nil {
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

func webhookTLSConfig(hook *v1.AlertReceiverWebhookSpec, insecure bool) (*tls.Config, error) {
	if insecure {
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
