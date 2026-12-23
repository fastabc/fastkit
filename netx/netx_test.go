package netx

import (
	"net/netip"
	"testing"
)

func TestParsePrefixOrAddr(t *testing.T) {
	p, err := ParsePrefixOrAddr("10.1.2.3")
	if err != nil || p.String() != "10.1.2.3/32" {
		t.Fatalf("ParsePrefixOrAddr(v4) = (%v, %v)", p, err)
	}
	p, err = ParsePrefixOrAddr("10.1.2.3/24")
	if err != nil || p.String() != "10.1.2.0/24" {
		t.Fatalf("ParsePrefixOrAddr(v4 cidr) = (%v, %v)", p, err)
	}
	p, err = ParsePrefixOrAddr("::ffff:192.0.2.5/120")
	if err != nil || p.String() != "192.0.2.0/24" {
		t.Fatalf("ParsePrefixOrAddr(v4-in-v6) = (%v, %v)", p, err)
	}
	p, err = ParsePrefixOrAddr("2001:db8::1")
	if err != nil || p.String() != "2001:db8::1/128" {
		t.Fatalf("ParsePrefixOrAddr(v6) = (%v, %v)", p, err)
	}
	// FK-R05: <96-bit IPv4-mapped IPv6 prefixes must remain IPv6, never collapse to 0.0.0.0/0.
	p, err = ParsePrefixOrAddr("::ffff:10.0.0.1/80")
	if err != nil || p.String() != "::/80" || !p.Addr().Is6() {
		t.Fatalf("ParsePrefixOrAddr(::ffff:10.0.0.1/80) = (%v, %v), want ::/80", p, err)
	}
	p, err = ParsePrefixOrAddr("::ffff:10.1.0.0/112")
	if err != nil || p.String() != "10.1.0.0/16" || !p.Addr().Is4() {
		t.Fatalf("ParsePrefixOrAddr(::ffff:10.1.0.0/112) = (%v, %v), want 10.1.0.0/16", p, err)
	}
	if !IsIPv6("::ffff:10.0.0.1/80") {
		t.Fatal("IsIPv6(::ffff:10.0.0.1/80) = false, want true")
	}
	if IsIPv6("::ffff:10.1.0.0/112") {
		t.Fatal("IsIPv6(::ffff:10.1.0.0/112) = true, want false")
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
