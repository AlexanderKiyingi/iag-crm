// Package seoaudit runs a single-page, on-page SEO audit of a URL a user
// submits. Because the URL comes from a user and the fetch runs inside the
// platform network, every connection is guarded against server-side request
// forgery: see guard.go for the rules and why they are enforced at dial time.
package seoaudit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
)

// ErrBlocked is returned (wrapped) when a URL or the address it resolves to is
// not allowed: a non-http(s) scheme, a port other than 80/443, or an IP in a
// loopback, private, link-local, multicast or otherwise non-public range.
var ErrBlocked = errors.New("target not allowed")

// blockedPrefixes are ranges that are not covered by the netip predicates
// used in classifyIP but must still never be reached from here.
var blockedPrefixes = []struct {
	prefix netip.Prefix
	reason string
}{
	{netip.MustParsePrefix("0.0.0.0/8"), "this-network"},
	{netip.MustParsePrefix("100.64.0.0/10"), "carrier-grade NAT"},
	{netip.MustParsePrefix("192.0.0.0/24"), "IETF protocol assignments"},
	{netip.MustParsePrefix("192.0.2.0/24"), "documentation"},
	{netip.MustParsePrefix("198.18.0.0/15"), "benchmarking"},
	{netip.MustParsePrefix("198.51.100.0/24"), "documentation"},
	{netip.MustParsePrefix("203.0.113.0/24"), "documentation"},
	{netip.MustParsePrefix("240.0.0.0/4"), "reserved"},
	{netip.MustParsePrefix("::/96"), "IPv4-compatible IPv6"},
	{netip.MustParsePrefix("64:ff9b::/96"), "NAT64"},
	{netip.MustParsePrefix("64:ff9b:1::/48"), "local NAT64"},
	{netip.MustParsePrefix("100::/64"), "discard"},
	{netip.MustParsePrefix("2001:db8::/32"), "documentation"},
	{netip.MustParsePrefix("2002::/16"), "6to4"},
	{netip.MustParsePrefix("fec0::/10"), "site-local"},
}

// classifyIP reports why ip must not be connected to, or "" when it is a
// public unicast address. IPv4-mapped IPv6 (::ffff:a.b.c.d) is unmapped first
// so a mapped private address is judged as the IPv4 address it is.
func classifyIP(ip netip.Addr) string {
	if !ip.IsValid() {
		return "invalid address"
	}
	ip = ip.Unmap()
	switch {
	case ip.IsUnspecified():
		return "unspecified"
	case ip.IsLoopback():
		return "loopback"
	case ip.IsPrivate(): // RFC 1918 and IPv6 ULA fc00::/7
		return "private"
	case ip.IsLinkLocalUnicast(): // 169.254/16 (incl. cloud metadata) and fe80::/10
		return "link-local"
	case ip.IsMulticast(), ip.IsLinkLocalMulticast(), ip.IsInterfaceLocalMulticast():
		return "multicast"
	}
	if ip.Is4() && ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return "broadcast"
	}
	for _, b := range blockedPrefixes {
		if b.prefix.Contains(ip) {
			return b.reason
		}
	}
	return ""
}

// guard holds the connection policy. The zero value is the production policy;
// the two relaxations exist only so tests can talk to httptest servers on
// 127.0.0.1 with a random port, and are unexported so nothing outside this
// package can switch them on.
type guard struct {
	allowLoopback bool // permit 127.0.0.0/8 and ::1 (tests only)
	allowAnyPort  bool // permit ports other than 80/443 (tests only)
}

func (g guard) checkPort(port string) error {
	if g.allowAnyPort {
		return nil
	}
	if port != "80" && port != "443" {
		return fmt.Errorf("%w: port %s (only 80 and 443 are audited)", ErrBlocked, port)
	}
	return nil
}

func (g guard) checkIP(ip netip.Addr) error {
	reason := classifyIP(ip)
	if reason == "" {
		return nil
	}
	if reason == "loopback" && g.allowLoopback {
		return nil
	}
	return fmt.Errorf("%w: %s is a %s address", ErrBlocked, ip.Unmap(), reason)
}

// checkURL validates scheme, host and port of a URL before any request (and
// again for each redirect target). The IP itself is checked at dial time.
func (g guard) checkURL(u *url.URL) error {
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return fmt.Errorf("%w: scheme %q (only http and https are audited)", ErrBlocked, u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%w: URL has no host", ErrBlocked)
	}
	if u.User != nil {
		return fmt.Errorf("%w: URLs with credentials are not audited", ErrBlocked)
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if strings.EqualFold(u.Scheme, "https") {
			port = "443"
		}
	}
	if err := g.checkPort(port); err != nil {
		return err
	}
	// A literal IP host can be rejected before dialling; names are resolved
	// and checked in control().
	if ip, err := netip.ParseAddr(strings.Trim(u.Hostname(), "[]")); err == nil {
		return g.checkIP(ip)
	}
	return nil
}

// control runs after DNS resolution, immediately before connect(2), with the
// exact address being connected to. Checking here rather than resolving the
// name ourselves first is what makes the guard DNS-rebinding safe: there is no
// second lookup between the check and the connection.
func (g guard) control(network, address string, _ syscall.RawConn) error {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBlocked, err)
	}
	if err := g.checkPort(port); err != nil {
		return err
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: unparseable address %q", ErrBlocked, host)
	}
	return g.checkIP(ip)
}

func (g guard) dialContext(timeoutDialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	d := *timeoutDialer
	d.Control = g.control
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch network {
		case "tcp", "tcp4", "tcp6":
		default:
			return nil, fmt.Errorf("%w: network %s", ErrBlocked, network)
		}
		return d.DialContext(ctx, network, addr)
	}
}
