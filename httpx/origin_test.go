package httpx_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/fastabc/fastkit/httpx"
	"github.com/fastabc/fastkit/netx"
)

func TestParseOrigin(t *testing.T) {
	for _, tc := range []struct {
		input, canonical, scheme, host string
		port                           uint16
	}{
		{"https://API.Example.Test:443", "https://api.example.test", "https", "api.example.test", 443},
		{"http://example.test:80", "http://example.test", "http", "example.test", 80},
		{"HTTP://example.test:8080", "http://example.test:8080", "http", "example.test", 8080},
		{"https://[::1]:443", "https://[::1]", "https", "::1", 443},
		{"https://[2001:DB8:0::1]:8443", "https://[2001:db8::1]:8443", "https", "2001:db8::1", 8443},
		{"https://127.0.0.1:80", "https://127.0.0.1:80", "https", "127.0.0.1", 80},
	} {
		got, err := httpx.ParseOrigin(tc.input, httpx.OriginOptions{})
		if err != nil || got.Canonical != tc.canonical || got.Scheme != tc.scheme || got.Authority.Host != tc.host || got.Authority.Port != tc.port {
			t.Fatalf("%q: got %+v %v", tc.input, got, err)
		}
	}
	request := httpx.OriginOptions{HTTPSOnly: true, Authority: netx.AuthorityOptions{AllowLeadingZeroPort: true}}
	a, err := httpx.ParseOrigin("https://API.Example.Test:0443", request)
	if err != nil || a.Canonical != "https://api.example.test" || !a.Authority.ExplicitPort {
		t.Fatalf("request normalization: %+v %v", a, err)
	}
	request.Authority.RequireCanonical = true
	if _, err := httpx.ParseOrigin("https://API.Example.Test:0443", request); err == nil {
		t.Fatal("noncanonical config accepted")
	}
	if _, err := httpx.ParseOrigin("HTTPS://api.example.test", request); err == nil {
		t.Fatal("noncanonical scheme accepted")
	}
	if _, err := httpx.ParseOrigin("https://api.example.test", request); err != nil {
		t.Fatalf("canonical config rejected: %v", err)
	}
	if _, err := httpx.ParseOrigin("http://api.example.test", request); !errors.Is(err, httpx.ErrInvalidOrigin) {
		t.Fatal("HTTPSOnly accepted HTTP")
	}
}

func TestParseOriginRejectsAmbiguity(t *testing.T) {
	for _, raw := range []string{"", "null", "*", "//example.test", "ftp://example.test", "httpſ://example.test", "https://", "https:///example.test", "https://example.test/", "https://example.test/path", "https://example.test?", "https://example.test#", "https://user@example.test", "https://example.test\\evil.test", "https://example%2etest", "https://example.test,https://evil.test", "https://example.test https://evil.test", "https://example.test\n", " https://example.test", "https://[::1]evil.test", "https://::1", "https://[fe80::1%25eth0]", "https://[127.0.0.1]", "https://127.1", "https://0177.0.0.1", "https://0x7f000001", "https://example.test:0", "https://example.test:0443", "https://" + strings.Repeat("a", 261)} {
		got, err := httpx.ParseOrigin(raw, httpx.OriginOptions{})
		if !errors.Is(err, httpx.ErrInvalidOrigin) || got != (httpx.Origin{}) {
			t.Fatalf("accepted %q: %+v %v", raw, got, err)
		}
	}
	for _, opts := range []httpx.OriginOptions{{Authority: netx.AuthorityOptions{DefaultPort: 443}}, {Authority: netx.AuthorityOptions{AllowBareIPv6: true}}} {
		if _, err := httpx.ParseOrigin("https://example.test", opts); !errors.Is(err, httpx.ErrInvalidOrigin) {
			t.Fatal("accepted non-URI authority option")
		}
	}
}

func FuzzOriginCanonicalRoundTrip(f *testing.F) {
	for _, raw := range []string{"https://API.Example.Test:0443", "http://example.test.", "https://[::1]:8443", "https://[::ffff:192.0.2.1]", "https://127.1", "null", "https://example.test", "httpſ://example.test"} {
		f.Add(raw, uint8(7))
	}
	f.Fuzz(func(t *testing.T, raw string, flags uint8) {
		opts := httpx.OriginOptions{HTTPSOnly: flags&8 != 0, Authority: netx.AuthorityOptions{AllowTrailingDot: flags&1 != 0, AllowLeadingZeroPort: flags&2 != 0, UnmapIPv4Mapped: flags&4 != 0}}
		a, err := httpx.ParseOrigin(raw, opts)
		if err != nil {
			return
		}
		opts.Authority.RequireCanonical = true
		b, err := httpx.ParseOrigin(a.Canonical, opts)
		if err != nil || a.Canonical != b.Canonical || a.Scheme != b.Scheme || a.Authority.Host != b.Authority.Host || a.Authority.IP != b.Authority.IP || a.Authority.Port != b.Authority.Port {
			t.Fatalf("canonical roundtrip: %+v -> %+v %v", a, b, err)
		}
	})
}
