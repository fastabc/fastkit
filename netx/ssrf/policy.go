package ssrf

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fastabc/fastkit/netx"
)

// NetworkStack selects IPv4/IPv6 ordering for SafeDialer.
type NetworkStack uint8

const (
	StackAuto NetworkStack = iota
	StackIPv4Prefer
	StackIPv4Only
	StackIPv6Only
)

var (
	// ErrBlockedDestination reports a target forbidden by SSRF policy.
	ErrBlockedDestination = errors.New("ssrf: outbound destination blocked by policy")
	// ErrRedirectBlocked reports an attempt to follow a disallowed HTTP redirect.
	ErrRedirectBlocked = errors.New("ssrf: outbound HTTP redirect blocked")
	// ErrInvalidURL reports a malformed or unsupported target URL.
	ErrInvalidURL = errors.New("ssrf: invalid URL")

	loopback4      = netip.AddrFrom4([4]byte{127, 0, 0, 1})
	loopback6      = netip.MustParseAddr("::1")
	cgnatPrefix    = netip.MustParsePrefix("100.64.0.0/10")
	nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
	nat64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	teredo         = netip.MustParsePrefix("2001::/32")
	globalUnicast6 = netip.MustParsePrefix("2000::/3")

	reservedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		cgnatPrefix,
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("3fff::/20"),
	}
)

// Resolver abstracts DNS resolution (*net.Resolver implements it).
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Policy defines zero-trust outbound destination and transport controls.
// CIDR precedence is DenyCIDRs > AllowCIDRs > BuiltinDefaultDeny. Invalid
// addresses/zones and unknown local-use NAT64 translation layouts cannot be
// authorized by an outer allow prefix; well-known NAT64 is checked as IPv4.
type Policy struct {
	AllowLoopback          bool
	AllowPrivateIPs        bool
	AllowPlainHTTP         bool
	AllowCIDRs             []netip.Prefix
	DenyCIDRs              []netip.Prefix
	AllowedPorts           []string
	Timeout                time.Duration
	DialTimeout            time.Duration // total DNS resolution and connection-attempt budget
	MaxIdleConns           int
	ResponseHeaderTimeout  time.Duration
	MaxResponseHeaderBytes int64
	DisableCompression     bool
	TLSClientConfig        *tls.Config
	Resolver               Resolver
	NetworkStack           NetworkStack
	FallbackDelay          time.Duration // default 300ms
	MaxRedirects           int           // default 0 (block all 30x redirects)
	DialControl            func(network, address string, c syscall.RawConn) error
}

// IsExplicitLoopbackHost reports whether host is literally localhost, 127.0.0.1,
// or ::1 without an IPv6 zone identifier.
func IsExplicitLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	if err != nil || addr.Zone() != "" {
		return false
	}
	return addr == loopback4 || addr == loopback6
}

func prefixMatches(list []netip.Prefix, ip netip.Addr) bool {
	for _, p := range list {
		if !p.IsValid() {
			continue
		}
		m := p.Masked()
		if m.Addr().Is4In6() && m.Bits() >= 96 {
			m = netip.PrefixFrom(m.Addr().Unmap(), m.Bits()-96).Masked()
		}
		if m.Contains(ip) {
			return true
		}
	}
	return false
}

// ValidateAddr unwraps IPv4-mapped IPv6 and the well-known /96 NAT64 prefix
// and enforces CIDR precedence. Local-use NAT64 can contain several prefix
// lengths, so its actual embedded target cannot be inferred and is denied.
// explicitLoopback must only be true for an allowed explicit loopback host.
func ValidateAddr(ip netip.Addr, policy Policy, explicitLoopback bool) error {
	if !ip.IsValid() || ip.Zone() != "" {
		return fmt.Errorf("%w: invalid address or zone identifier", ErrBlockedDestination)
	}
	rawIP := ip
	ip = ip.Unmap()

	// Explicit DenyCIDRs always win (checking both unmapped and original forms).
	if prefixMatches(policy.DenyCIDRs, ip) || (rawIP != ip && prefixMatches(policy.DenyCIDRs, rawIP)) {
		return fmt.Errorf("%w: address %s matches deny CIDR", ErrBlockedDestination, ip)
	}
	// Only the well-known /96 layout has a known embedded IPv4 offset.
	// RFC 6052 local-use networks can use shorter subprefixes, where the
	// last 32 bits are not the destination (e.g. /64 encodes octets at
	// offsets 9..12). Without the configured translator prefix, fail closed.
	if ip.Is6() && nat64Local.Contains(ip) {
		return fmt.Errorf("%w: unsupported local NAT64 translation layout", ErrBlockedDestination)
	}
	if ip.Is6() && nat64WellKnown.Contains(ip) {
		b := ip.As16()
		embedded := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		return ValidateAddr(embedded, policy, false)
	}
	// Explicit AllowCIDRs bypass built-in default deny rules (never DenyCIDRs or zone checks).
	if prefixMatches(policy.AllowCIDRs, ip) || (rawIP != ip && prefixMatches(policy.AllowCIDRs, rawIP)) {
		return nil
	}

	if ip.Is6() {
		if sixToFour.Contains(ip) || teredo.Contains(ip) {
			return fmt.Errorf("%w: blocked tunnel IPv6 address %s", ErrBlockedDestination, ip)
		}
		if !globalUnicast6.Contains(ip) {
			if ip.IsLoopback() && explicitLoopback {
				return nil
			}
			if policy.AllowPrivateIPs && ip.IsPrivate() {
				return nil
			}
			return fmt.Errorf("%w: blocked non-global IPv6 address %s", ErrBlockedDestination, ip)
		}
	}

	if ip.IsLoopback() {
		if explicitLoopback {
			return nil
		}
		return fmt.Errorf("%w: blocked loopback address %s", ErrBlockedDestination, ip)
	}

	if !ip.IsGlobalUnicast() ||
		ip.IsUnspecified() ||
		ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return fmt.Errorf("%w: blocked non-routable or link-local address %s", ErrBlockedDestination, ip)
	}

	if slices.ContainsFunc(reservedPrefixes, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		if !policy.AllowPrivateIPs || !cgnatPrefix.Contains(ip) {
			return fmt.Errorf("%w: blocked reserved address %s", ErrBlockedDestination, ip)
		}
	}

	if !policy.AllowPrivateIPs && ip.IsPrivate() {
		return fmt.Errorf("%w: blocked private address %s", ErrBlockedDestination, ip)
	}
	return nil
}

// ValidateURL validates syntax, scheme, port, and literal IP / localhost policy.
func ValidateURL(raw string, policy Policy) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("%w: empty URL", ErrInvalidURL)
	}
	for i := range len(raw) {
		if raw[i] <= 0x20 || raw[i] >= 0x7f || raw[i] == '\\' {
			return fmt.Errorf("%w: disallowed control, whitespace, or backslash character", ErrInvalidURL)
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.User != nil || u.Fragment != "" || strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("%w: malformed URL", ErrInvalidURL)
	}

	scheme := strings.ToLower(u.Scheme)
	var defaultPort uint16
	switch scheme {
	case "https":
		defaultPort = 443
	case "http":
		defaultPort = 80
	default:
		return fmt.Errorf("%w: unsupported scheme %q", ErrInvalidURL, u.Scheme)
	}

	auth, err := netx.ParseAuthority(u.Host, netx.AuthorityOptions{
		DefaultPort: defaultPort,
	})
	if err != nil {
		return fmt.Errorf("%w: invalid authority", ErrInvalidURL)
	}
	host := auth.Host
	port := strconv.FormatUint(uint64(auth.Port), 10)
	explicitLoopback := policy.AllowLoopback && IsExplicitLoopbackHost(host)

	if scheme == "http" && !policy.AllowPlainHTTP && !explicitLoopback {
		return fmt.Errorf("%w: plain HTTP is not allowed for %q", ErrBlockedDestination, host)
	}
	if len(policy.AllowedPorts) > 0 && !slices.Contains(policy.AllowedPorts, port) {
		return fmt.Errorf("%w: port %q is not allowed", ErrBlockedDestination, port)
	}
	if auth.IP.IsValid() {
		return ValidateAddr(auth.IP, policy, explicitLoopback)
	}
	if !policy.AllowLoopback && (host == "localhost" || strings.HasSuffix(host, ".localhost")) {
		return fmt.Errorf("%w: loopback hostname %q is not allowed", ErrBlockedDestination, host)
	}
	return nil
}
