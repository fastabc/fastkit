package netx_test

import (
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/fastabc/fastkit/netx"
)

func TestAuthorityNormalization(t *testing.T) {
	for _, tc := range []struct {
		input, canonical, host string
		port                   uint16
		explicit               bool
		ip                     string
	}{
		{"Example.COM", "example.com", "example.com", 443, false, ""},
		{"Example.COM:443", "example.com", "example.com", 443, true, ""},
		{"Example.COM:8443", "example.com:8443", "example.com", 8443, true, ""},
		{"localhost", "localhost", "localhost", 443, false, ""},
		{"xn--bcher-kva.example:65535", "xn--bcher-kva.example:65535", "xn--bcher-kva.example", 65535, true, ""},
		{"api.0xg", "api.0xg", "api.0xg", 443, false, ""},
		{"127.0.0.1:443", "127.0.0.1", "127.0.0.1", 443, true, "127.0.0.1"},
		{"[2001:0DB8:0:0:0:0:0:1]:443", "[2001:db8::1]", "2001:db8::1", 443, true, "2001:db8::1"},
		{"[::1]:80", "[::1]:80", "::1", 80, true, "::1"},
		{"[::ffff:c000:201]:443", "[::ffff:192.0.2.1]", "::ffff:192.0.2.1", 443, true, "::ffff:192.0.2.1"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := netx.ParseAuthority(tc.input, netx.AuthorityOptions{DefaultPort: 443})
			if err != nil || got.Canonical != tc.canonical || got.Host != tc.host || got.Port != tc.port || got.ExplicitPort != tc.explicit {
				t.Fatalf("got %+v, %v", got, err)
			}
			var wantIP netip.Addr
			if tc.ip != "" {
				wantIP = netip.MustParseAddr(tc.ip)
			}
			if got.IP != wantIP {
				t.Fatalf("IP %v want %v", got.IP, wantIP)
			}
		})
	}

	// Effective default port is not an explicitly supplied port.
	a, err := netx.ParseAuthority("a.test", netx.AuthorityOptions{})
	if err != nil || a.Port != 0 || a.ExplicitPort || a.Canonical != "a.test" {
		t.Fatalf("no default: %+v %v", a, err)
	}
	a, err = netx.ParseAuthority("a.test:80", netx.AuthorityOptions{})
	if err != nil || a.Port != 80 || !a.ExplicitPort || a.Canonical != "a.test:80" {
		t.Fatalf("no default explicit: %+v %v", a, err)
	}
	a, err = netx.ParseAuthority("[::1]:80", netx.AuthorityOptions{DefaultPort: 80})
	if err != nil || a.Canonical != "[::1]" || a.Port != 80 {
		t.Fatalf("HTTP default: %+v %v", a, err)
	}
}

func TestAuthorityStrictSyntax(t *testing.T) {
	invalid := []string{"", "example.com.", " example.com", "example.com ", "example.com\t", "EXAMPLE.COM\n", "https://example.com", "example.com/", "example.com?q=a", "example.com#x", "user@example.com", "example.com\\x", "*.example.com", "example%2ecom", "bücher.example", "httpſ.example", "example.com,evil.test", "[example.com]", "[127.0.0.1]", "[fe80::1%en0]", "::1", "[::1", "[::1]more", "[::1]:", "[::1]:443:1", "example.com:", "example.com:0", "example.com:0443", "example.com:65536", "example.com:+443", "example.com:-1", "example.com:https", "example.com:443 ", "example.com:4３3", "example.com::443", "127.1", "0177.0.0.1", "127.0.0.01", "0x7f000001", "2130706433", "0", "0x", "foo.123", "foo.0Xdead", "127.0.0.1.", "foo..bar", "-foo.bar", "foo-.bar", "_foo.bar", strings.Repeat("a", 64) + ".test", strings.Repeat("a", 261)}
	for _, raw := range invalid {
		t.Run(raw, func(t *testing.T) {
			got, err := netx.ParseAuthority(raw, netx.AuthorityOptions{DefaultPort: 443})
			if !errors.Is(err, netx.ErrInvalidAuthority) || got != (netx.Authority{}) {
				t.Fatalf("accepted invalid authority: %+v %v", got, err)
			}
		})
	}
	longest := strings.Join([]string{strings.Repeat("a", 63), strings.Repeat("b", 63), strings.Repeat("c", 63), strings.Repeat("d", 61)}, ".")
	got, err := netx.ParseAuthority(longest+":65535", netx.AuthorityOptions{DefaultPort: 443})
	if err != nil || got.Host != longest {
		t.Fatalf("maximum DNS length: %+v %v", got, err)
	}
	if _, err := netx.ParseAuthority(longest+"e", netx.AuthorityOptions{}); err == nil {
		t.Fatal("accepted >253-byte DNS name")
	}
}

// Golden syntax vectors taken from the existing FastCert and FastIAM
// consumers. These are not imports or calls into those modules: they prove
// the shared primitive can express the intended formatting differences
// without weakening its strict default or silently changing existing helpers.
func TestAuthorityConsumerProfiles(t *testing.T) {
	certRequest := netx.AuthorityOptions{DefaultPort: 443, AllowLeadingZeroPort: true}
	certConfig := certRequest
	certConfig.RequireCanonical = true
	iamRequest := netx.AuthorityOptions{DefaultPort: 443, AllowTrailingDot: true, AllowBareIPv6: true, UnmapIPv4Mapped: true}
	for _, tc := range []struct {
		raw, cert, config, iam string
	}{
		{"Api.Example.Test:443", "api.example.test", "", "api.example.test"},
		{"api.example.test", "api.example.test", "api.example.test", "api.example.test"},
		{"api.example.test:8443", "api.example.test:8443", "api.example.test:8443", "api.example.test:8443"},
		{"api.example.test:0443", "api.example.test", "", ""},
		{"api.example.test.", "", "", "api.example.test"},
		{"::1", "", "", "[::1]"},
		{"[::ffff:127.0.0.1]", "[::ffff:127.0.0.1]", "[::ffff:127.0.0.1]", "127.0.0.1"},
		{"[::FFFF:C000:201]:9443", "[::ffff:192.0.2.1]:9443", "", "192.0.2.1:9443"},
		{"127.1", "", "", ""},
		{"127.0.0.1.", "", "", ""},
		{" api.example.test", "", "", ""},
		{"api.example.test..", "", "", ""},
		{"https://api.example.test", "", "", ""},
		{"[127.0.0.1]:443", "", "", ""},
	} {
		for _, profile := range []struct {
			name string
			opts netx.AuthorityOptions
			want string
		}{{"cert-request", certRequest, tc.cert}, {"cert-config", certConfig, tc.config}, {"iam-request", iamRequest, tc.iam}} {
			t.Run(profile.name+"/"+tc.raw, func(t *testing.T) {
				got, err := netx.ParseAuthority(tc.raw, profile.opts)
				if profile.want == "" {
					if err == nil {
						t.Fatalf("accepted %+v", got)
					}
					return
				}
				if err != nil || got.Canonical != profile.want {
					t.Fatalf("got %+v %v want %s", got, err, profile.want)
				}
			})
		}
	}
}

func TestExplicitBind(t *testing.T) {
	for _, raw := range []string{"127.0.0.1:443", "0.0.0.0:0", "192.0.2.4:65535", "[::]:0", "[::1]:443", "[::ffff:127.0.0.1]:9443", "[2001:0DB8::1]:443"} {
		got, err := netx.ParseExplicitBind(raw)
		want := netip.MustParseAddrPort(raw)
		if err != nil || got != want {
			t.Fatalf("%s: got %v %v want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"", "localhost:443", "example.test:443", "127.0.0.1", "[::1]", "::1:443", "[127.0.0.1]:443", ":443", "127.0.0.1:", "127.0.0.1:0443", "127.0.0.1:65536", "127.0.0.1:-1", "[fe80::1%eth0]:443", "239.1.2.3:443", "[ff02::1]:443", "[::ffff:224.0.0.1]:443", " 127.0.0.1:443", "127.1:443"} {
		if got, err := netx.ParseExplicitBind(raw); !errors.Is(err, netx.ErrInvalidBind) || got.IsValid() {
			t.Fatalf("accepted invalid bind %q: %v %v", raw, got, err)
		}
	}
	if !netx.IsLoopbackBind("localhost:443") || !netx.IsPrivateBind("10.0.0.1:443") {
		t.Fatal("existing bind classifier semantics changed")
	}
}

func FuzzAuthorityCanonicalRoundTrip(f *testing.F) {
	for _, raw := range []string{"Example.COM:0443", "[::ffff:192.0.2.1]:8443", "example.test.", "::1", "127.1", "foo.0x", "a.test", "[::1]", ""} {
		f.Add(raw, uint16(443), uint8(15))
	}
	f.Fuzz(func(t *testing.T, raw string, def uint16, flags uint8) {
		opts := netx.AuthorityOptions{DefaultPort: def, AllowTrailingDot: flags&1 != 0, AllowBareIPv6: flags&2 != 0, AllowLeadingZeroPort: flags&4 != 0, UnmapIPv4Mapped: flags&8 != 0}
		a, err := netx.ParseAuthority(raw, opts)
		if err != nil {
			return
		}
		opts.RequireCanonical = true
		b, err := netx.ParseAuthority(a.Canonical, opts)
		if err != nil || a.Canonical != b.Canonical || a.Host != b.Host || a.IP != b.IP || a.Port != b.Port {
			t.Fatalf("canonical roundtrip failed: %+v -> %+v %v", a, b, err)
		}
	})
}
