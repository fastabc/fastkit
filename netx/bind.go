package netx

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// IsLoopbackBind reports whether listen names only the local host. Wildcards,
// private LAN addresses, and DNS names other than localhost are rejected.
func IsLoopbackBind(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil || host == "" {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return asciiLocalhost(host)
	}
	return addr.IsLoopback()
}

// IsPrivateBind reports whether listen is loopback, private, or link-local.
// Wildcards and names other than localhost are rejected.
func IsPrivateBind(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil || host == "" {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return asciiLocalhost(host)
	}
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

// DNS case normalization is ASCII-only. Unicode simple-folding can match
// e.g. localhoſt even though it is not the literal localhost name.
func asciiLocalhost(host string) bool {
	return len(host) == len("localhost") && strings.EqualFold(host, "localhost")
}

// ParseRemoteAddr parses a remote "host:port" or bare IP string into a valid
// unmapped netip.Addr (rejecting addresses carrying IPv6 zones).
func ParseRemoteAddr(raw string) (netip.Addr, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, fmt.Errorf("netx: empty remote address")
	}
	host := s
	if h, _, err := net.SplitHostPort(s); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("netx: invalid remote address %q: %w", raw, err)
	}
	if addr.Zone() != "" {
		return netip.Addr{}, fmt.Errorf("netx: remote address %q must not carry zone", raw)
	}
	return addr.Unmap(), nil
}
