package netx

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"testing"
)

func TestParsePrefixOrAddr(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"10.1.2.3", "10.1.2.3/32"}, {"10.1.2.3/24", "10.1.2.0/24"},
		{"::ffff:192.0.2.5/120", "192.0.2.0/24"}, {"2001:db8::1", "2001:db8::1/128"},
		{"::ffff:10.0.0.1/80", "::/80"}, {"::ffff:10.1.0.0/112", "10.1.0.0/16"},
	} {
		want := netip.MustParsePrefix(tc.want)
		p, err := ParsePrefixOrAddr(tc.input)
		if p != want || err != nil || IsIPv6(tc.input) != want.Addr().Is6() {
			t.Errorf("ParsePrefixOrAddr(%q) = (%v, %v); want %v with matching family", tc.input, p, err, want)
		}
	}
}

func TestHostHelpers(t *testing.T) {
	h, p := ParseHostPort("[2001:db8::1]:8443")
	if h != "2001:db8::1" || p != "8443" {
		t.Fatalf("ParseHostPort = (%q, %q)", h, p)
	}
	if got := BracketIPv6("2001:db8::1"); got != "[2001:db8::1]" {
		t.Fatalf("BracketIPv6 = %q", got)
	}
	if got := BracketIPv6("127.0.0.1:8080"); got != "127.0.0.1:8080" {
		t.Fatalf("BracketIPv6(v4) = %q", got)
	}
	v4, err := FirstIPv4([]netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("192.0.2.1")})
	if err != nil || !v4.Is4() {
		t.Fatalf("FirstIPv4 = (%v, %v)", v4, err)
	}
}

func TestBareIPv6HasNoPort(t *testing.T) {
	for _, addr := range []string{"2001:db8::1", "::1", "::ffff:192.0.2.1", "2001:db8:1:2:3:4:5:6"} {
		if h, p := ParseHostPort(addr); h != addr || p != "" {
			t.Errorf("%s split into %q and %q", addr, h, p)
		}
	}
}

func TestCoalescePrefixes(t *testing.T) {
	if got := CoalescePrefixes([]netip.Prefix{{}}); len(got) != 0 {
		t.Errorf("invalid singleton: %v", got)
	}
	for _, raw := range []string{"192.0.2.123/24", "192.0.2.0/24", "2001:db8::1/64"} {
		p := netip.MustParsePrefix(raw)
		in := []netip.Prefix{p}
		if got := CoalescePrefixes(in); len(got) != 1 || got[0] != p.Masked() || in[0] != p {
			t.Errorf("CoalescePrefixes(%v) = %v; input after call: %v", p, got, in)
		}
	}
	in := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/24"),
		netip.MustParsePrefix("10.0.1.0/24"),
		netip.MustParsePrefix("10.0.2.0/24"),
		netip.MustParsePrefix("10.0.3.0/24"),
		netip.MustParsePrefix("2001:db8:0:0::/64"),
		netip.MustParsePrefix("2001:db8:0:1::/64"),
	}
	got := CoalescePrefixes(in)
	if len(got) != 2 || got[0].String() != "10.0.0.0/22" || got[1].String() != "2001:db8::/63" {
		t.Fatalf("CoalescePrefixes = %v, want [10.0.0.0/22 2001:db8::/63]", got)
	}
}

func TestBindHelpersAndRemoteAddr(t *testing.T) {
	if !IsLoopbackBind("127.0.0.1:8080") || !IsLoopbackBind("[::1]:8080") || IsLoopbackBind("0.0.0.0:8080") {
		t.Fatal("IsLoopbackBind mismatch")
	}
	if !IsPrivateBind("192.168.1.1:80") || IsPrivateBind("8.8.8.8:80") {
		t.Fatal("IsPrivateBind mismatch")
	}
	if addr, err := ParseRemoteAddr("[::ffff:192.0.2.5]:443"); err != nil || addr.String() != "192.0.2.5" {
		t.Fatalf("ParseRemoteAddr = (%v, %v)", addr, err)
	}
	if _, err := ParseRemoteAddr("fe80::1%eth0"); err == nil {
		t.Fatal("expected zone rejection")
	}
}

type wrapConn struct {
	net.Conn
	_ []byte // legal value wrapper that cannot be compared for equality
}

func (w wrapConn) Unwrap() net.Conn { return w.Conn }

func TestUnwrapAndCloseWrite(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		if err == nil {
			_ = c.Close()
		}
	}()
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	w := raw
	for range 16 {
		w = wrapConn{Conn: w}
	}
	if UnwrapTCPConn(w) != raw {
		t.Fatal("underlying connection not found after exactly 16 wrappers")
	}
	cycle := &wrapConn{}
	cycle.Conn = cycle
	for _, bad := range []net.Conn{wrapConn{Conn: w}, cycle} {
		if UnwrapTCPConn(bad) != nil || !errors.Is(CloseWrite(bad), errors.ErrUnsupported) {
			t.Error("wrapper depth limit not enforced")
		}
	}
	TuneTCP(w)
	ApplySocketBuffers(w, 64<<10, 64<<10)
	if err := CloseWrite(w); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	<-done
}

func TestTrustedProxyMatcherAndZeroAlloc(t *testing.T) {
	m, err := NewTrustedProxyMatcher([]string{"10.0.0.0/8", "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	h := http.Header{}
	h.Add("X-Forwarded-For", "203.0.113.7, 198.51.100.9, 10.1.2.3")
	got := m.ClientAddr(netip.MustParseAddr("127.0.0.1"), h)
	if got.String() != "198.51.100.9" {
		t.Fatalf("ClientAddr = %s, want 198.51.100.9", got)
	}
	// Untrusted peer ignores XFF completely.
	if u := m.ClientAddr(netip.MustParseAddr("192.0.2.5"), h); u.String() != "192.0.2.5" {
		t.Fatalf("untrusted peer ClientAddr = %s", u)
	}
	// Zone ID stops traversal.
	zh := http.Header{}
	zh.Add("X-Forwarded-For", "fe80::1%eth0")
	if z := m.ClientAddr(netip.MustParseAddr("127.0.0.1"), zh); z.String() != "127.0.0.1" {
		t.Fatalf("zone header should fall back to remote, got %s", z)
	}
}

func BenchmarkTrustedProxyClientAddr(b *testing.B) {
	m, _ := NewTrustedProxyMatcher([]string{"10.0.0.0/8", "127.0.0.1"})
	h := http.Header{}
	h.Add("X-Forwarded-For", "203.0.113.7, 198.51.100.9, 10.1.2.3")
	remote := netip.MustParseAddr("127.0.0.1")
	b.ReportAllocs()
	for b.Loop() {
		_ = m.ClientAddr(remote, h)
	}
}

func TestMappedTrustedProxy(t *testing.T) {
	hdr := http.Header{"X-Forwarded-For": {"198.51.100.11"}}
	for _, entry := range []string{"::ffff:192.0.2.0/120", "192.0.2.0/24", "::ffff:192.0.2.4"} {
		m, err := NewTrustedProxyMatcher([]string{entry})
		if err != nil {
			t.Fatal(err)
		}
		for _, peer := range []string{"192.0.2.4", "::ffff:192.0.2.4"} {
			addr := netip.MustParseAddr(peer)
			if !m.Trusts(addr) || m.ClientAddr(addr, hdr).String() != "198.51.100.11" {
				t.Errorf("failed for %s via %s", peer, entry)
			}
		}
	}
	m, err := NewTrustedProxyMatcher([]string{"::ffff:192.0.2.0/80"})
	if err != nil || m.Trusts(netip.MustParseAddr("192.0.2.4")) || !m.Trusts(netip.MustParseAddr("::1")) {
		t.Errorf("short prefix: %v", err)
	}
}

func TestBindClassifierRejectsUnicodeLookalike(t *testing.T) {
	if !IsLoopbackBind("LOCALHOST:80") || !IsPrivateBind("LOCALHOST:80") {
		t.Fatal("ASCII case-insensitive localhost must continue to work")
	}
	if IsLoopbackBind("localhoſt:80") || IsPrivateBind("localhoſt:80") {
		t.Fatal("Unicode case-folding authorized a different hostname")
	}
}

func TestTrustedProxyRejectsMappedPeerWithZone(t *testing.T) {
	m, err := NewTrustedProxyMatcher([]string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	remote := netip.MustParseAddr("::ffff:127.0.0.1%zone")
	h := http.Header{"X-Forwarded-For": []string{"198.51.100.1"}}
	if m.Trusts(remote) || m.ClientAddr(remote, h) != remote {
		t.Fatal("unmapping a zoned peer must not grant trusted-proxy status")
	}
}
