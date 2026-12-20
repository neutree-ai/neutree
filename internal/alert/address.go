package alert

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"github.com/pkg/errors"
)

// BlockedAddressError is returned when a webhook connection would reach an
// address the AddressPolicy denies.
type BlockedAddressError struct {
	Addr   netip.Addr
	Reason string
}

func (e *BlockedAddressError) Error() string {
	return fmt.Sprintf("receiver address %s is not allowed: %s", e.Addr, e.Reason)
}

// DefaultBlockReason says why addr can never be a webhook receiver, or "" when
// it can. Private ranges stay allowed: on-premises receivers are often
// adapters on the intranet. An IPv4-mapped IPv6 address counts as its IPv4 one.
func DefaultBlockReason(addr netip.Addr) string {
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
	p := &AddressPolicy{}

	for _, list := range []struct {
		cidrs []string
		out   *[]netip.Prefix
	}{{deny, &p.Deny}, {allow, &p.Allow}} {
		for _, c := range list.cidrs {
			c = strings.TrimSpace(c)
			if c == "" {
				continue
			}

			prefix, err := netip.ParsePrefix(c)
			if err != nil {
				return nil, errors.Wrapf(err, "invalid CIDR %q", c)
			}

			*list.out = append(*list.out, prefix.Masked())
		}
	}

	return p, nil
}

// Check returns a *BlockedAddressError when addr is denied.
func (p *AddressPolicy) Check(addr netip.Addr) error {
	addr = addr.Unmap()

	if p != nil {
		for _, prefix := range p.Deny {
			if prefix.Contains(addr) {
				return &BlockedAddressError{Addr: addr, Reason: "denied by --alert-webhook-deny-cidrs"}
			}
		}
	}

	reason := DefaultBlockReason(addr)
	if reason == "" {
		return nil
	}

	if p != nil {
		for _, prefix := range p.Allow {
			if prefix.Contains(addr) {
				return nil
			}
		}
	}

	return &BlockedAddressError{Addr: addr, Reason: reason}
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

	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
