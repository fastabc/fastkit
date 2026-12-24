package netx

import (
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

// ErrInvalidAuthority denotes a malformed or disallowed authority syntax.
// It deliberately does not echo untrusted input.
var ErrInvalidAuthority = errors.New("netx: invalid authority")

// ErrInvalidBind denotes a malformed or disallowed explicit listener address.
var ErrInvalidBind = errors.New("netx: invalid explicit bind address")

// AuthorityOptions chooses syntax normalization, not authorization. The zero
// value accepts only a concrete ASCII DNS name or literal IP using bracketed
// IPv6 and, optionally, a canonical decimal nonzero port; it rejects DNS
// trailing dots, bare IPv6, zones, userinfo, whitespace and ambiguous numeric
// DNS spellings. RequireCanonical also rejects any spelling that differs from
// the result (e.g. uppercase DNS, expanded IPv6 or explicit default port).
//
// AllowBareIPv6 is for non-URI legacy inputs only, never a port-bearing IPv6
// literal. AllowTrailingDot permits one DNS root dot, not dotted IP aliases.
// UnmapIPv4Mapped intentionally changes the identity of mapped IPv6 literals;
// use only when the consumer's policy treats those addresses as IPv4.
type AuthorityOptions struct {
	DefaultPort          uint16
	RequireCanonical     bool
	AllowTrailingDot     bool
	AllowLeadingZeroPort bool
	AllowBareIPv6        bool
	UnmapIPv4Mapped      bool
}

// Authority is a parsed host with an effective port and canonical wire form.
// Host is DNS-lowercase or an unbracketed canonical IP. IP is invalid for DNS.
// Port is the explicit port or DefaultPort (zero only when both are absent).
// ExplicitPort describes the input, even when canonicalization omits a default
// port. Compare Canonical values (under the same options) to match authorities.
type Authority struct {
	Host         string
	Port         uint16
	Canonical    string
	ExplicitPort bool
	IP           netip.Addr
}

// ParseAuthority accepts the host[:port] portion of an authority, never a URL,
// credentials, a DNS wildcard, an address zone, or a service name. Numeric
// IPv4 aliases such as 127.1, 0177.0.0.1, 0x7f000001 and decimal integers are
// rejected instead of interpreted as DNS labels by one layer and IPv4 by
// another. This function performs no DNS resolution or trust decision.
func ParseAuthority(raw string, opts AuthorityOptions) (Authority, error) {
	if raw == "" || len(raw) > 260 {
		return Authority{}, ErrInvalidAuthority
	}
	name, port, _, ok := splitAuthority(raw, opts.AllowBareIPv6)
	if !ok {
		return Authority{}, ErrInvalidAuthority
	}
	host, ip, ok := normalizeAuthorityHost(name, opts.AllowTrailingDot, opts.UnmapIPv4Mapped)
	if !ok {
		return Authority{}, ErrInvalidAuthority
	}

	result := Authority{Host: host, IP: ip, Port: opts.DefaultPort, ExplicitPort: port != ""}
	if port != "" {
		n, ok := authorityPort(port, false, opts.AllowLeadingZeroPort)
		if !ok {
			return Authority{}, ErrInvalidAuthority
		}
		result.Port = n
	}

	switch {
	case result.Port != 0 && result.Port != opts.DefaultPort:
		result.Canonical = net.JoinHostPort(host, strconv.FormatUint(uint64(result.Port), 10))
	case ip.Is6():
		result.Canonical = "[" + host + "]"
	default:
		result.Canonical = host
	}
	if opts.RequireCanonical && raw != result.Canonical {
		return Authority{}, ErrInvalidAuthority
	}
	return result, nil
}

func splitAuthority(raw string, allowBareIPv6 bool) (name, port string, bracketed, ok bool) {
	if raw[0] == '[' {
		end := strings.IndexByte(raw, ']')
		if end <= 1 {
			return "", "", false, false
		}
		name = raw[1:end]
		// Brackets surround an IPv6 literal only. Validate before any mapped
		// IPv6 normalization, which could otherwise admit bracketed IPv4.
		ip, err := netip.ParseAddr(name)
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return "", "", false, false
		}
		tail := raw[end+1:]
		if tail == "" {
			return name, "", true, true
		}
		if len(tail) < 2 || tail[0] != ':' {
			return "", "", false, false
		}
		return name, tail[1:], true, true
	}

	if strings.ContainsAny(raw, "[]") {
		return "", "", false, false
	}
	colon := strings.IndexByte(raw, ':')
	if colon < 0 {
		return raw, "", false, true
	}
	if strings.ContainsRune(raw[colon+1:], ':') {
		if allowBareIPv6 {
			ip, err := netip.ParseAddr(raw)
			if err == nil && ip.Is6() && ip.Zone() == "" {
				return raw, "", false, true
			}
		}
		return "", "", false, false
	}
	if colon == 0 || colon == len(raw)-1 {
		return "", "", false, false
	}
	return raw[:colon], raw[colon+1:], false, true
}

// normalizeAuthorityHost validates before canonicalizing. In particular, a DNS
// name carrying a root dot must not be converted to an otherwise valid IP.
func normalizeAuthorityHost(raw string, allowTrailingDot, unmap bool) (string, netip.Addr, bool) {
	if ip, err := netip.ParseAddr(raw); err == nil {
		if ip.Zone() != "" {
			return "", netip.Addr{}, false
		}
		if unmap {
			ip = ip.Unmap()
		}
		return ip.String(), ip, true
	}
	if allowTrailingDot {
		raw = strings.TrimSuffix(raw, ".")
	}
	if len(raw) == 0 || len(raw) > 253 {
		return "", netip.Addr{}, false
	}

	// Validate all DNS labels as concrete ASCII names, not URL reg-names.
	// A-labels (xn--) are accepted as ASCII; IDNA conversion is deliberately
	// outside this syntax-only helper.
	start := 0
	for i := 0; i <= len(raw); i++ {
		if i == len(raw) || raw[i] == '.' {
			n := i - start
			if n == 0 || n > 63 || raw[start] == '-' || raw[i-1] == '-' {
				return "", netip.Addr{}, false
			}
			if i == len(raw) && endsInNumericLabel(raw[start:i]) {
				return "", netip.Addr{}, false
			}
			start = i + 1
			continue
		}
		c := raw[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
			return "", netip.Addr{}, false
		}
	}
	return strings.ToLower(raw), netip.Addr{}, true
}

// Browser URL parsers may attempt IPv4 parsing whenever the final label is
// decimal or represents a hexadecimal number, even if the full input would
// be rejected as an IP by netip. Reject such noncanonical aliases as DNS.
func endsInNumericLabel(label string) bool {
	if asciiDigits(label) {
		return true
	}
	if len(label) < 2 || label[0] != '0' || (label[1] != 'x' && label[1] != 'X') {
		return false
	}
	for i := 2; i < len(label); i++ {
		c := label[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func asciiDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func authorityPort(s string, allowZero, allowLeadingZero bool) (uint16, bool) {
	if !asciiDigits(s) || (!allowLeadingZero && len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 16)
	return uint16(n), err == nil && (allowZero || n > 0)
}

// ParseExplicitBind validates a numeric IP:port listener address (including
// bracketed IPv6 and port zero for an ephemeral listener). It preserves mapped
// IPv6 literals, accepts the unspecified address for deliberate wildcard binds,
// and rejects DNS names, IPv6 zones, multicast, service names and leading-zero
// port spellings. The caller still chooses whether loopback/private/public
// or wildcard binds are allowed. Existing IsLoopbackBind and IsPrivateBind
// remain the deliberately more permissive classification helpers.
func ParseExplicitBind(raw string) (netip.AddrPort, error) {
	if raw == "" || len(raw) > 260 {
		return netip.AddrPort{}, ErrInvalidBind
	}
	name, port, bracketed, ok := splitAuthority(raw, false)
	if !ok || port == "" {
		return netip.AddrPort{}, ErrInvalidBind
	}
	ip, err := netip.ParseAddr(name)
	n, validPort := authorityPort(port, true, false)
	if err != nil || ip.Zone() != "" || ip.Unmap().IsMulticast() || !validPort || ip.Is6() != bracketed {
		return netip.AddrPort{}, ErrInvalidBind
	}
	return netip.AddrPortFrom(ip, n), nil
}
