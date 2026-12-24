package ssrf

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"
)

const (
	defaultDialTimeout   = 10 * time.Second
	defaultFallbackDelay = 300 * time.Millisecond
	defaultKeepAlive     = 30 * time.Second
)

// SafeDialer validates every resolved IP before dialing with RFC 8305 Happy Eyeballs.
type SafeDialer struct {
	dialer *net.Dialer
	policy Policy
}

// NewDialer constructs a SafeDialer enforcing policy on every dial attempt.
func NewDialer(policy Policy) *SafeDialer {
	dialTimeout := policy.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	if policy.Timeout > 0 && dialTimeout > policy.Timeout {
		dialTimeout = policy.Timeout
	}
	p := policy
	p.AllowCIDRs = slices.Clone(policy.AllowCIDRs)
	p.DenyCIDRs = slices.Clone(policy.DenyCIDRs)
	p.AllowedPorts = slices.Clone(policy.AllowedPorts)
	return &SafeDialer{
		dialer: &net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: defaultKeepAlive,
			Control:   policy.DialControl,
		},
		policy: p,
	}
}

// DialContext resolves host for TCP or UDP, fails closed if ANY resolved IP
// violates policy, then dials allowed candidates using Happy Eyeballs. A
// configured DialTimeout bounds the full lookup and all connection attempts.
func (d *SafeDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	switch network {
	case "tcp", "tcp4", "tcp6", "udp", "udp4", "udp6":
	default:
		return nil, fmt.Errorf("%w: unsupported IP transport network", ErrInvalidURL)
	}
	if d.policy.NetworkStack > StackIPv6Only {
		return nil, fmt.Errorf("%w: invalid address family policy", ErrBlockedDestination)
	}
	ctx, cancel := context.WithTimeout(ctx, d.dialer.Timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	if len(d.policy.AllowedPorts) > 0 && !slices.Contains(d.policy.AllowedPorts, port) {
		return nil, fmt.Errorf("%w: port %q is not allowed", ErrBlockedDestination, port)
	}
	lowerHost := strings.ToLower(strings.TrimSpace(host))
	explicitLoopback := d.policy.AllowLoopback && IsExplicitLoopbackHost(lowerHost)

	lookupNet := "ip"
	switch d.policy.NetworkStack {
	case StackIPv4Only:
		lookupNet = "ip4"
	case StackIPv6Only:
		lookupNet = "ip6"
	}

	var candidates []netip.Addr
	if parsed, err := netip.ParseAddr(lowerHost); err == nil {
		candidates = []netip.Addr{parsed}
	} else {
		resolver := d.policy.Resolver
		if resolver == nil {
			resolver = net.DefaultResolver
		}
		ips, err := resolver.LookupNetIP(ctx, lookupNet, lowerHost)
		if err != nil {
			return nil, err
		}
		candidates = ips
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%w: no IP addresses resolved for %q", ErrBlockedDestination, host)
	}
	// Fail closed if ANY resolved IP violates policy (defeats dual-record DNS rebinding).
	for _, ip := range candidates {
		// The plain-HTTP exception for an explicit local host is safe only
		// if resolution actually stays on loopback.
		if explicitLoopback && !ip.Unmap().IsLoopback() {
			return nil, fmt.Errorf("%w: explicit loopback host resolved outside loopback", ErrBlockedDestination)
		}
		if err := ValidateAddr(ip, d.policy, explicitLoopback); err != nil {
			return nil, err
		}
	}
	ordered := orderDialCandidates(candidates, d.policy.NetworkStack)
	if len(ordered) == 0 {
		return nil, fmt.Errorf("%w: no matching IP family resolved for %q", ErrBlockedDestination, host)
	}
	return happyEyeballsDial(ctx, d.dialer.DialContext, network, port, ordered, d.policy.FallbackDelay)
}

func dialNetworkForAddr(network string, ip netip.Addr) string {
	ip = ip.Unmap()
	switch network {
	case "tcp", "udp":
		if ip.Is4() {
			return network + "4"
		}
		return network + "6"
	default:
		return network
	}
}

func orderDialCandidates(candidates []netip.Addr, stack NetworkStack) []netip.Addr {
	var v4, v6 []netip.Addr
	firstIs6 := false
	for i, raw := range candidates {
		ip := raw.Unmap()
		if i == 0 && ip.Is6() {
			firstIs6 = true
		}
		if ip.Is4() {
			if !slices.Contains(v4, ip) {
				v4 = append(v4, ip)
			}
		} else if ip.Is6() {
			if !slices.Contains(v6, ip) {
				v6 = append(v6, ip)
			}
		}
	}
	switch stack {
	case StackIPv4Only:
		return v4
	case StackIPv6Only:
		return v6
	case StackIPv4Prefer:
		return interleaveAddrs(v4, v6)
	default:
		if firstIs6 {
			return interleaveAddrs(v6, v4)
		}
		return interleaveAddrs(v4, v6)
	}
}

func interleaveAddrs(primary, secondary []netip.Addr) []netip.Addr {
	out := make([]netip.Addr, 0, len(primary)+len(secondary))
	for i := 0; i < len(primary) || i < len(secondary); i++ {
		if i < len(primary) {
			out = append(out, primary[i])
		}
		if i < len(secondary) {
			out = append(out, secondary[i])
		}
	}
	return out
}

type dialResult struct {
	conn net.Conn
	err  error
}

func happyEyeballsDial(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), network, port string, ordered []netip.Addr, fallbackDelay time.Duration) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ordered) == 1 {
		ip := ordered[0]
		conn, err := dial(ctx, dialNetworkForAddr(network, ip), net.JoinHostPort(ip.String(), port))
		if ctxErr := ctx.Err(); ctxErr != nil {
			err = ctxErr
		}
		if err != nil && conn != nil {
			_ = conn.Close()
			conn = nil
		}
		return conn, err
	}
	if fallbackDelay <= 0 {
		fallbackDelay = defaultFallbackDelay
	}
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Ownership transfers only when the coordinator receives the result.
	results := make(chan dialResult)
	start := func(ip netip.Addr) {
		go func(target netip.Addr) {
			conn, err := dial(raceCtx, dialNetworkForAddr(network, target), net.JoinHostPort(target.String(), port))
			select {
			case results <- dialResult{conn: conn, err: err}:
			case <-raceCtx.Done():
				if conn != nil {
					_ = conn.Close()
				}
			}
		}(ip)
	}

	start(ordered[0])
	launched, completed := 1, 0
	var firstErr error
	timer := time.NewTimer(fallbackDelay)
	defer timer.Stop()

	for completed < len(ordered) {
		var tick <-chan time.Time
		if launched < len(ordered) {
			tick = timer.C
		}
		select {
		case res := <-results:
			completed++
			if res.err == nil && res.conn != nil {
				if err := ctx.Err(); err != nil {
					_ = res.conn.Close()
					return nil, err
				}
				cancel()
				return res.conn, nil
			}
			if res.conn != nil {
				_ = res.conn.Close()
			}
			if firstErr == nil && res.err != nil {
				firstErr = res.err
			}
			if completed == launched && launched < len(ordered) {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				start(ordered[launched])
				launched++
				if launched < len(ordered) {
					timer.Reset(fallbackDelay)
				}
			}
		case <-tick:
			if launched < len(ordered) {
				start(ordered[launched])
				launched++
				if launched < len(ordered) {
					timer.Reset(fallbackDelay)
				}
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, fmt.Errorf("%w: unable to connect", ErrBlockedDestination)
}
