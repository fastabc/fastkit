package ruleset

import (
	"net/netip"
	"strings"
	"testing"
)

func TestRuleJSONRejectsAmbiguousStructure(t *testing.T) {
	for _, tc := range []struct {
		format Format
		data   string
	}{
		{FormatCanonicalJSON, `null`},
		{FormatCanonicalJSON, `{"host_exact":["denied.local"],"HOST_EXACT":["allowed.local"]}`},
		{FormatCanonicalJSON, `{"host_exact":["denied.local"],"host_\u0065xact":["allowed.local"]}`},
		{FormatSingBox, `{"version":2,"rules":[null]}`},
		{FormatSingBox, `{"version":2,"rules":[{"domain":["denied.local"],"DOMAIN":["allowed.local"]}]}`},
	} {
		if _, _, err := Parse(strings.NewReader(tc.data), tc.format, ParseOptions{Strict: true}); err == nil {
			t.Errorf("accepted ambiguous rule document %s", tc.data)
		}
	}
}

func TestMatcherRejectsAmbiguousAuthorityAndZone(t *testing.T) {
	rs := &RuleSet{HostExact: []string{"allowed.local"}, IPCIDRs: []netip.Prefix{netip.MustParsePrefix("fe80::/64")}}
	m := rs.Compile()
	for _, s := range []string{"allowed.local", "ALLOWED.LOCAL.:443"} {
		if !m.MatchHost(s) {
			t.Errorf("missed valid authority %q", s)
		}
	}
	for _, s := range []string{"allowed.local:garbage", "[allowed.local]junk", "allowed.local:65536"} {
		if m.MatchHost(s) {
			t.Errorf("matched invalid authority %q", s)
		}
	}
	if !m.MatchIP(netip.MustParseAddr("fe80::1")) || m.MatchIP(netip.MustParseAddr("fe80::1%eth0")) {
		t.Error("zoned addresses must not match an unzoned prefix")
	}
}
