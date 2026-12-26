package ssrf

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

type staticResolver map[string][]netip.Addr

func (r staticResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	return r[host], nil
}

func TestValidateAddrPrecedenceAndTransitionAddrs(t *testing.T) {
	pol := Policy{
		AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("10.1.0.0/16")},
		DenyCIDRs:  []netip.Prefix{netip.MustParsePrefix("10.1.2.0/24")},
	}
	if err := ValidateAddr(netip.MustParseAddr("10.1.1.5"), pol, false); err != nil {
		t.Fatalf("AllowCIDR should permit 10.1.1.5: %v", err)
	}
	if err := ValidateAddr(netip.MustParseAddr("10.1.2.5"), pol, false); !errors.Is(err, ErrBlockedDestination) {
		t.Fatalf("DenyCIDR must beat AllowCIDR: %v", err)
	}
	for _, blocked := range []string{
		"127.0.0.1",
		"169.254.169.254",
		"64:ff9b::169.254.169.254", // NAT64 wrapping cloud metadata
		"64:ff9b:1::127.0.0.1",     // local NAT64 wrapping loopback
		"2002:0a00:0001::1",        // 6to4
		"2001:0000::1",             // Teredo
		"::ffff:127.0.0.1",         // IPv4-mapped loopback
		"fe80::1%eth0",             // zone ID
	} {
		if err := ValidateAddr(netip.MustParseAddr(blocked), Policy{}, false); !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("ValidateAddr(%s) = %v, want ErrBlockedDestination", blocked, err)
		}
	}
}

func TestDualRecordDNSFailClosed(t *testing.T) {
	d := NewDialer(Policy{
		Resolver: staticResolver{
			"dual.example": {
				netip.MustParseAddr("93.184.216.34"),
				netip.MustParseAddr("127.0.0.1"),
			},
		},
	})
	if _, err := d.DialContext(context.Background(), "tcp", "dual.example:443"); !errors.Is(err, ErrBlockedDestination) {
		t.Fatalf("dual-record DNS must fail closed, got: %v", err)
	}
}

func TestValidateURLAndRedirectBlocking(t *testing.T) {
	if err := ValidateURL("http://example.com/hook", Policy{}); !errors.Is(err, ErrBlockedDestination) {
		t.Fatalf("plain http must be blocked by default: %v", err)
	}
	if err := ValidateURL("https://user:pass@example.com/", Policy{}); !errors.Is(err, ErrInvalidURL) {
		t.Fatalf("userinfo must be rejected: %v", err)
	}

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redir.Close()

	client := NewHTTPClient(Policy{AllowLoopback: true, AllowPlainHTTP: true})
	resp, err := client.Get(redir.URL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("default client must block redirect, got: %v", err)
	}
}

type rejectingResolver struct{}

var errLookup = errors.New("unexpected lookup")

func (rejectingResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return nil, errLookup
}

func TestInitialURLPolicy(t *testing.T) {
	for _, tc := range []struct {
		url       string
		allowHTTP bool
		want      error
	}{
		{"http://example.invalid/", false, ErrBlockedDestination},
		{"https://user@example.invalid/", false, ErrInvalidURL},
		{"http://example.invalid/", true, errLookup},
		{"https://example.invalid/", false, errLookup},
	} {
		c := NewHTTPClient(Policy{AllowPlainHTTP: tc.allowHTTP, Resolver: rejectingResolver{}})
		resp, err := c.Get(tc.url)
		if resp != nil {
			_ = resp.Body.Close()
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", tc.url, err, tc.want)
		}
	}
}

func TestNAT64DenyPrecedence(t *testing.T) {
	outer := netip.MustParsePrefix("64:ff9b::/96")
	inner := netip.MustParsePrefix("192.0.2.0/24")
	ip := netip.MustParseAddr("64:ff9b::192.0.2.1")
	for _, pair := range [][2]netip.Prefix{{outer, inner}, {inner, outer}} {
		p := Policy{DenyCIDRs: []netip.Prefix{pair[0]}, AllowCIDRs: []netip.Prefix{pair[1]}}
		if err := ValidateAddr(ip, p, false); !errors.Is(err, ErrBlockedDestination) {
			t.Fatalf("deny %s: %v", pair[0], err)
		}
	}
	if err := ValidateAddr(ip, Policy{AllowCIDRs: []netip.Prefix{inner}}, false); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAddr(ip, Policy{AllowCIDRs: []netip.Prefix{outer}}, false); !errors.Is(err, ErrBlockedDestination) {
		t.Fatal("translation prefix must not authorize embedded reserved address")
	}
}

type countedConn struct {
	net.Conn
	closed atomic.Int32
}

func (c *countedConn) Close() error {
	c.closed.Add(1)
	return nil
}

func TestDialRaceClosesUnclaimedConnections(t *testing.T) {
	for _, cancelEarly := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var both sync.WaitGroup
			both.Add(2)
			conns := map[string]*countedConn{"192.0.2.1:443": {}, "192.0.2.2:443": {}}
			dial := func(_ context.Context, _, addr string) (net.Conn, error) {
				both.Done()
				both.Wait()
				if cancelEarly {
					cancel()
				}
				return conns[addr], nil
			}
			addrs := []netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}
			winner, err := happyEyeballsDial(ctx, dial, "tcp", "443", addrs, time.Millisecond)
			if winner != nil {
				if cancelEarly {
					t.Fatal("canceled dial returned a live connection")
				}
				if err != nil {
					t.Fatal(err)
				}
				_ = winner.Close()
			} else if !cancelEarly || !errors.Is(err, context.Canceled) {
				t.Fatalf("unexpected dial result: %v", err)
			}
			synctest.Wait()
			for addr, c := range conns {
				if n := c.closed.Load(); n != 1 {
					t.Errorf("%s closed %d times", addr, n)
				}
			}
		})
	}
}

type requestBody struct {
	*strings.Reader
	closed bool
}

func (b *requestBody) Close() error {
	b.closed = true
	return nil
}

func TestClientChecksURLWithIdleConnection(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	client := NewHTTPClient(Policy{AllowLoopback: true})
	defer client.CloseIdleConnections()
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	body := &requestBody{Reader: strings.NewReader("test")}
	u := strings.Replace(srv.URL, "://", "://user@", 1)
	postResp, err := client.Post(u, "text/plain", body)
	if postResp != nil {
		_ = postResp.Body.Close()
	}
	if !errors.Is(err, ErrInvalidURL) || !body.closed || requests.Load() != 1 {
		t.Fatalf("rejected request: err=%v closed=%t requests=%d", err, body.closed, requests.Load())
	}
}

func TestLocalNAT64UnknownLayoutFailsClosed(t *testing.T) {
	// RFC 6052 /64 translation within the local-use /48 embeds 10.0.0.1
	// at indexes 9..12. Its last 32 bits look like public 1.0.0.0.
	ip := netip.MustParseAddr("64:ff9b:1:0:a:0:100:0")
	for _, p := range []Policy{
		{},
		{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("64:ff9b:1::/48")}},
		{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("1.0.0.0/8")}},
	} {
		if err := ValidateAddr(ip, p, false); !errors.Is(err, ErrBlockedDestination) {
			t.Fatalf("ambiguous NAT64 layout: %v", err)
		}
	}
	if err := ValidateAddr(netip.MustParseAddr("64:ff9b::8.8.8.8"), Policy{}, false); err != nil {
		t.Fatal("well-known /96 public mapping must continue to work", err)
	}
}

func TestDialerRejectsNonIPNetworkAndInvalidStack(t *testing.T) {
	d := NewDialer(Policy{Resolver: rejectingResolver{}})
	for _, network := range []string{"unix", "unixgram", "unixpacket", "ip:icmp", ""} {
		if _, err := d.DialContext(context.Background(), network, "example.invalid:443"); !errors.Is(err, ErrInvalidURL) {
			t.Fatalf("non-IP transport %q: %v", network, err)
		}
	}
	d = NewDialer(Policy{NetworkStack: NetworkStack(255), Resolver: rejectingResolver{}})
	if _, err := d.DialContext(context.Background(), "tcp", "example.invalid:443"); !errors.Is(err, ErrBlockedDestination) {
		t.Fatal("unknown address family policy must fail before resolution", err)
	}
}

func TestPlainHTTPLocalhostMustResolveOnlyToLoopback(t *testing.T) {
	var attempted atomic.Int32
	policy := Policy{
		AllowLoopback: true,
		Resolver: staticResolver{
			"localhost": {netip.MustParseAddr("93.184.216.34")},
		},
		// No external connection can occur: fail the socket hook before connect.
		DialControl: func(_, _ string, _ syscall.RawConn) error {
			attempted.Add(1)
			return errors.New("synthetic pre-connect guard")
		},
	}
	c := NewHTTPClient(policy)
	blockedResp, err := c.Get("http://localhost:43123/")
	if blockedResp != nil {
		_ = blockedResp.Body.Close()
	}
	if !errors.Is(err, ErrBlockedDestination) || attempted.Load() != 0 {
		t.Fatalf("explicit localhost escaped loopback: %v, dial attempts=%d", err, attempted.Load())
	}
	// A legitimate explicit localhost still works without globally allowing
	// plain HTTP, using the real local socket and no external DNS.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c = NewHTTPClient(Policy{
		AllowLoopback: true,
		Resolver:      staticResolver{"localhost": {netip.MustParseAddr("127.0.0.1")}},
	})
	defer c.CloseIdleConnections()
	resp, err := c.Get(strings.Replace(srv.URL, "127.0.0.1", "localhost", 1))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatal("local HTTP exception no longer works")
	}
}

func TestClientRejectsOpaqueAuthorityMismatch(t *testing.T) {
	var attempted atomic.Int32
	client := NewHTTPClient(Policy{
		AllowLoopback: true,
		Resolver:      staticResolver{"remote.invalid": {netip.MustParseAddr("93.184.216.34")}},
		DialControl: func(_, _ string, _ syscall.RawConn) error {
			attempted.Add(1)
			return errors.New("synthetic pre-connect guard")
		},
	})
	body := &requestBody{Reader: strings.NewReader("fixture")}
	req, err := http.NewRequest(http.MethodPost, "http://remote.invalid:43123/", body)
	if err != nil {
		t.Fatal(err)
	}
	req.URL.Opaque = "//localhost:43123/"
	// The string representation previously passed the loopback HTTP
	// exception even though http.Transport would dial URL.Host.
	resp, err := client.Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrInvalidURL) || !body.closed || attempted.Load() != 0 {
		t.Fatalf("opaque URL: err=%v closed=%t dial attempts=%d", err, body.closed, attempted.Load())
	}
}

type blockedResolver struct{}

func (blockedResolver) LookupNetIP(ctx context.Context, _, _ string) ([]netip.Addr, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestDialTimeoutIncludesDNS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		d := NewDialer(Policy{DialTimeout: 40 * time.Millisecond, Resolver: blockedResolver{}})
		start := time.Now()
		if _, err := d.DialContext(ctx, "tcp", "example.invalid:443"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 40*time.Millisecond {
			t.Fatalf("DNS exceeded the configured dial budget: %v", elapsed)
		}
	})
}

func TestDialCancellationClosesSingleWinnerAndKeepsContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &countedConn{}
	conn, err := happyEyeballsDial(ctx, func(context.Context, string, string) (net.Conn, error) {
		cancel()
		return c, nil
	}, "tcp", "443", []netip.Addr{netip.MustParseAddr("192.0.2.1")}, time.Millisecond)
	if conn != nil || !errors.Is(err, context.Canceled) || c.closed.Load() != 1 {
		t.Fatalf("single connection escaped cancellation: conn=%v err=%v closed=%d", conn, err, c.closed.Load())
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		dial := func(ctx context.Context, _, addr string) (net.Conn, error) {
			if addr == "192.0.2.1:443" {
				return nil, errors.New("first candidate failed")
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		_, err := happyEyeballsDial(ctx, dial, "tcp", "443",
			[]netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")}, time.Millisecond)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("first dial error hid cancellation:", err)
		}
	})
}

func TestValidateURLRejectsAmbiguousNumericHostsAndLeadingZeroPorts(t *testing.T) {
	p := Policy{AllowLoopback: true, AllowPrivateIPs: true}
	for _, raw := range []string{
		"https://127.1/",
		"https://0x7f000001/",
		"https://0177.0.0.1/",
		"https://2130706433/",
		"https://example.com:0443/",
		"https://example.com:00/",
	} {
		if err := ValidateURL(raw, p); !errors.Is(err, ErrInvalidURL) {
			t.Errorf("ValidateURL(%q) = %v, want ErrInvalidURL", raw, err)
		}
	}
}
