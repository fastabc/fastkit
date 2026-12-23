package ssrf

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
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
	if _, err := client.Get(redir.URL); !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("default client must block redirect, got: %v", err)
	}
}
