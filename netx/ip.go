package netx

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// IsIPv4 reports whether s is an IPv4 address or IPv4 CIDR prefix.
func IsIPv4(s string) bool {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Addr().Is4()
	}
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Is4()
	}
	return false
}

// IsIPv6 reports whether s is an IPv6 address or IPv6 CIDR prefix (excluding
// IPv4-mapped IPv6 addresses and >=96-bit prefixes contained inside ::ffff:0:0/96).
// Prefixes shorter than /96 (such as ::ffff:10.0.0.1/80, whose masked form is
// ::/80) remain IPv6.
func IsIPv6(s string) bool {
	if p, err := netip.ParsePrefix(s); err == nil {
		m := p.Masked()
		return m.Addr().Is6() && !m.Addr().Is4In6()
	}
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Is6() && !a.Is4In6()
	}
	return false
}

// ParsePrefixOrAddr parses either a CIDR prefix ("10.0.0.0/8") or a bare IP
// address ("10.0.0.1", normalized to /32 or /128). IPv4-mapped IPv6 addresses
// and prefixes with mask length >= 96 are unmapped to canonical IPv4 form.
// IPv4-mapped prefixes shorter than /96 (e.g. "::ffff:10.0.0.1/80") stay in
// IPv6 form ("::/80") rather than silently collapsing to 0.0.0.0/0.
func ParsePrefixOrAddr(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return netip.Prefix{}, fmt.Errorf("netx: empty IP/CIDR")
	}
	if strings.IndexByte(s, '/') >= 0 {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("netx: invalid CIDR %q: %w", s, err)
		}
		addr := p.Addr()
		if addr.Is4In6() && p.Bits() >= 96 {
			return netip.PrefixFrom(addr.Unmap(), p.Bits()-96).Masked(), nil
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("netx: invalid IP %q: %w", s, err)
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// ParseHostPort accepts plain hosts, host:port, or [v6]:port. When no port is
// present, port is returned empty and host is the original string.
func ParseHostPort(s string) (host, port string) {
	if strings.HasPrefix(s, "[") {
		if end := strings.IndexByte(s, ']'); end > 0 {
			host = s[1:end]
			rest := s[end+1:]
			if strings.HasPrefix(rest, ":") {
				port = rest[1:]
			}
			return
		}
	}
	if i := strings.LastIndexByte(s, ':'); i >= 0 && !strings.ContainsRune(s[i+1:], ':') {
		return s[:i], s[i+1:]
	}
	return s, ""
}

// SplitHostPortDefault behaves like net.SplitHostPort but tolerates missing
// ports by returning defaultPort.
func SplitHostPortDefault(s, defaultPort string) (string, string, error) {
	if s == "" {
		return "", "", fmt.Errorf("netx: empty host")
	}
	if strings.HasPrefix(s, "[") || strings.ContainsRune(s, ':') {
		return net.SplitHostPort(s)
	}
	return s, defaultPort, nil
}

// BracketIPv6 wraps host in square brackets when it is a raw unbracketed IPv6
// literal. Hostnames, IPv4 literals, and already-bracketed hosts are unchanged.
func BracketIPv6(host string) string {
	if host == "" || host[0] == '[' || strings.Count(host, ":") < 2 {
		return host
	}
	return "[" + host + "]"
}

// FirstIPv4 returns the first IPv4 address if present, else the first address.
func FirstIPv4(addrs []netip.Addr) (netip.Addr, error) {
	for _, a := range addrs {
		if a.Is4() {
			return a, nil
		}
	}
	if len(addrs) == 0 {
		return netip.Addr{}, fmt.Errorf("netx: no addresses")
	}
	return addrs[0], nil
}
