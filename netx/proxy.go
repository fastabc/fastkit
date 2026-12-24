package netx

import (
	"fmt"
	"net/http"
	"net/netip"
	"strings"
)

const maxForwardedForBytes = 8192

// TrustedProxyMatcher is an immutable, zero-allocation X-Forwarded-For resolver.
// A nil matcher never trusts forwarded headers.
type TrustedProxyMatcher struct {
	addrs    []netip.Addr
	prefixes []netip.Prefix
}

// NewTrustedProxyMatcher compiles trusted literal proxy IPs and CIDR prefixes.
// Empty entries are skipped; malformed entries return an error.
func NewTrustedProxyMatcher(entries []string) (*TrustedProxyMatcher, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	m := &TrustedProxyMatcher{}
	for _, raw := range entries {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if strings.Contains(entry, "/") {
			p, err := ParsePrefixOrAddr(entry)
			if err != nil {
				return nil, fmt.Errorf("netx: invalid trusted proxy %q: %w", raw, err)
			}
			m.prefixes = append(m.prefixes, p)
			continue
		}
		addr, err := netip.ParseAddr(entry)
		if err != nil {
			return nil, fmt.Errorf("netx: invalid trusted proxy %q: %w", raw, err)
		}
		if addr.Zone() != "" {
			return nil, fmt.Errorf("netx: trusted proxy %q must not carry zone", raw)
		}
		m.addrs = append(m.addrs, addr.Unmap())
	}
	if len(m.addrs) == 0 && len(m.prefixes) == 0 {
		return nil, nil
	}
	return m, nil
}

// Trusts reports whether addr matches one of the configured trusted proxies.
func (m *TrustedProxyMatcher) Trusts(addr netip.Addr) bool {
	if m == nil || !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	for _, literal := range m.addrs {
		if addr == literal {
			return true
		}
	}
	for _, prefix := range m.prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// ClientAddr walks X-Forwarded-For right-to-left while each hop is trusted,
// enforcing an 8 KiB total header budget and rejecting IPv6 zones with zero
// heap allocations.
func (m *TrustedProxyMatcher) ClientAddr(remote netip.Addr, header http.Header) netip.Addr {
	if m == nil || !remote.IsValid() || remote.Zone() != "" || header == nil {
		return remote
	}
	addr := remote.Unmap()
	lines := header.Values("X-Forwarded-For")
	if len(lines) == 0 {
		return addr
	}
	budget := maxForwardedForBytes - (len(lines) - 1)
	for _, line := range lines {
		if len(line) > budget {
			return addr
		}
		budget -= len(line)
	}
	for l := len(lines) - 1; l >= 0; l-- {
		line := lines[l]
		for {
			if !m.Trusts(addr) {
				return addr
			}
			i := strings.LastIndexByte(line, ',')
			hop, err := netip.ParseAddr(strings.TrimSpace(line[i+1:]))
			if err != nil || hop.Zone() != "" {
				return addr
			}
			addr = hop.Unmap()
			if i < 0 {
				break
			}
			line = line[:i]
		}
	}
	return addr
}
