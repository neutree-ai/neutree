package callout

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type NetworkOptions struct {
	TrustedHost           string
	AllowCIDRs, DenyCIDRs []string
	MaxInflightTotal      int
}

func (o NetworkOptions) Validate() error {
	if o.TrustedHost != "" {
		host, port, err := net.SplitHostPort(o.TrustedHost)
		if err != nil || host == "" || strings.ContainsAny(host, "/?#@%") || strings.IndexFunc(host, unicode.IsSpace) >= 0 {
			return fmt.Errorf("invalid callout trusted host %q", o.TrustedHost)
		}

		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return fmt.Errorf("invalid callout trusted port %q", port)
		}
	}

	for _, entries := range [][]string{o.AllowCIDRs, o.DenyCIDRs} {
		for _, s := range entries {
			if _, err := netip.ParsePrefix(s); err != nil {
				return fmt.Errorf("invalid callout CIDR %q", s)
			}
		}
	}

	return nil
}

func newAddressFilter(o NetworkOptions) func(host, port string, ips []netip.Addr) []netip.Addr {
	parse := func(ss []string) []netip.Prefix {
		var out []netip.Prefix

		for _, v := range ss {
			p, _ := netip.ParsePrefix(v)
			out = append(out, p)
		}

		return out
	}
	allow, deny := parse(o.AllowCIDRs), parse(o.DenyCIDRs)
	matches := func(ip netip.Addr, ranges []netip.Prefix) bool {
		for _, p := range ranges {
			if p.Contains(ip) {
				return true
			}
		}

		return false
	}
	trustedHost, trustedPort, _ := net.SplitHostPort(o.TrustedHost)

	return func(host, port string, ips []netip.Addr) []netip.Addr {
		// A trailing dot changes DNS search behavior, so keep it in the comparison.
		trusted := trustedHost != "" && strings.EqualFold(host, trustedHost) && port == trustedPort
		allowed := make([]netip.Addr, 0, len(ips))

		for _, ip := range ips {
			if ip.Zone() != "" {
				continue
			}

			ip = ip.Unmap()
			if trusted && ip.IsGlobalUnicast() {
				allowed = append(allowed, ip)
				continue
			}

			permitted := !matches(ip, deny) &&
				(ip.IsGlobalUnicast() && (len(allow) == 0 || matches(ip, allow)) || ip.IsLoopback() && matches(ip, allow))
			if permitted {
				allowed = append(allowed, ip)
			}
		}

		return allowed
	}
}

func restrictedDialer(o NetworkOptions) func(context.Context, string, string) (net.Conn, error) {
	filter := newAddressFilter(o)
	dialer := net.Dialer{Timeout: 2 * time.Second}

	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}

		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}

		if len(ips) == 0 {
			return nil, errors.New("empty DNS answer")
		}

		allowed := filter(host, port, ips)
		if len(allowed) == 0 {
			return nil, errors.New("restricted callout address")
		}

		for _, ip := range allowed {
			var conn net.Conn

			conn, err = dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
		}

		if err == nil {
			return nil, errors.New("empty DNS answer")
		}

		return nil, err
	}
}
