package ruleset

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"
)

func TestClashDomainYAML(t *testing.T) {
	input := `
# Clash domain provider
payload:
  - 'exact.local'
  - '.subonly.local'
  - '+.both.local'
  - '*.wild.local'
`
	rs, rep, err := Parse(strings.NewReader(input), FormatAuto, ParseOptions{Strict: true})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if rep.Format != FormatClashDomain || rep.Added != 4 {
		t.Fatalf("report = %+v", rep)
	}
	m := rs.Compile()

	cases := []struct {
		host string
		want bool
	}{
		{"exact.local", true},
		{"a.exact.local", false},
		{"subonly.local", false},
		{"a.subonly.local", true},
		{"a.b.subonly.local", true},
		{"both.local", true},
		{"api.both.local:443", true},
		{"wild.local", false},
		{"v1.wild.local", true},
		{"other.local", false},
	}
	for _, tc := range cases {
		if got := m.MatchHost(tc.host); got != tc.want {
			t.Fatalf("MatchHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestClashClassicalStrictAndSkip(t *testing.T) {
	input := `
DOMAIN,api.corp.local
DOMAIN-SUFFIX,svc.local
DOMAIN-KEYWORD,secret
IP-CIDR,10.0.0.0/8,no-resolve
SRC-IP-CIDR,192.0.2.10/32
GEOIP,CN
`
	if _, _, err := Parse(strings.NewReader(input), FormatAuto, ParseOptions{Strict: true}); err == nil {
		t.Fatal("expected strict parse to reject disabled keyword / GEOIP")
	}

	rs, rep, err := Parse(strings.NewReader(input), FormatAuto, ParseOptions{
		Strict:        false,
		AllowKeywords: true,
	})
	if err != nil {
		t.Fatalf("non-strict Parse: %v", err)
	}
	if rep.Format != FormatClashClassical || rep.Added != 4 || len(rep.Skipped) != 2 {
		t.Fatalf("report = %+v", rep)
	}
	m := rs.Compile()
	if !m.MatchHost("api.corp.local") || !m.MatchHost("svc.local") || !m.MatchHost("a.svc.local") {
		t.Fatal("expected classical domain matches")
	}
	if !m.MatchHost("my-secret-app.local") {
		t.Fatal("expected keyword match")
	}
	if !m.MatchIP(netip.MustParseAddr("10.12.34.56")) {
		t.Fatal("expected destination IP match")
	}
	// FK-R03: SRC-IP-CIDR must never be conflated into destination IPCIDRs.
	if m.MatchIP(netip.MustParseAddr("192.0.2.10")) || m.MatchIP(netip.MustParseAddr("192.0.2.11")) {
		t.Fatal("unexpected SRC-IP-CIDR match in destination IP set")
	}
}

func TestSingBoxJSON(t *testing.T) {
	input := `{
  "version": 2,
  "rules": [
    {
      "domain": ["exact.corp"],
      "domain_suffix": ["inclusive.corp", ".strictsub.corp"],
      "ip_cidr": ["10.1.0.0/24", "10.1.1.0/24", "2001:db8::/32"]
    }
  ]
}`
	rs, rep, err := Parse(strings.NewReader(input), FormatAuto, ParseOptions{Strict: true})
	if err != nil {
		t.Fatalf("Parse sing-box: %v", err)
	}
	if rep.Format != FormatSingBox {
		t.Fatalf("format = %q, want sing-box", rep.Format)
	}
	m := rs.Compile()
	if !m.MatchHost("exact.corp") || m.MatchHost("a.exact.corp") {
		t.Fatal("sing-box exact mismatch")
	}
	if !m.MatchHost("inclusive.corp") || !m.MatchHost("a.inclusive.corp") {
		t.Fatal("sing-box inclusive suffix mismatch")
	}
	if m.MatchHost("strictsub.corp") || !m.MatchHost("a.strictsub.corp") {
		t.Fatal("sing-box strict subdomain mismatch")
	}
	// 10.1.0.0/24 and 10.1.1.0/24 should merge into 1 IPv4 range + 1 IPv6 range = 2 ranges.
	if st := m.Stats(); st.IPRanges != 2 {
		t.Fatalf("Stats.IPRanges = %d, want 2 (adjacent CIDRs merged)", st.IPRanges)
	}
	if !m.MatchIP(netip.MustParseAddr("::ffff:10.1.1.99")) {
		t.Fatal("expected IPv4-mapped IPv6 address to match")
	}
	if !m.MatchIP(netip.MustParseAddr("2001:db8::1234")) || m.MatchIP(netip.MustParseAddr("2001:db9::1")) {
		t.Fatal("IPv6 CIDR mismatch")
	}
}

func TestSingBoxStrictFidelityAndWholeRuleSkip(t *testing.T) {
	cases := []struct {
		name string
		doc  string
	}{
		{
			name: "unknown_field_source_port",
			doc:  `{"version":2,"rules":[{"domain":["leak.example"],"source_port":[443]}]}`,
		},
		{
			name: "source_ip_cidr_with_ip_cidr",
			doc:  `{"version":2,"rules":[{"domain":["leak.example"],"ip_cidr":["10.0.0.0/24"],"source_ip_cidr":["192.0.2.0/24"]}]}`,
		},
		{
			name: "domain_regex_with_domain",
			doc:  `{"version":2,"rules":[{"domain":["leak.example"],"domain_regex":["^foo"]}]}`,
		},
		{
			name: "disabled_keyword_with_domain",
			doc:  `{"version":2,"rules":[{"domain":["leak.example"],"domain_keyword":["foo"]}]}`,
		},
		{
			name: "trailing_garbage",
			doc:  `{"version":2,"rules":[]} trailing`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := Parse(strings.NewReader(tc.doc), FormatSingBox, ParseOptions{Strict: true}); err == nil {
				t.Fatalf("Strict Parse should reject %s", tc.name)
			}
			if tc.name == "trailing_garbage" {
				return
			}
			rs, rep, err := Parse(strings.NewReader(tc.doc), FormatSingBox, ParseOptions{Strict: false})
			if err != nil {
				t.Fatalf("non-strict Parse(%s): %v", tc.name, err)
			}
			if rep.Added != 0 || len(rep.Skipped) != 1 {
				t.Fatalf("report(%s) = %+v, want Added=0 Skipped=1", tc.name, rep)
			}
			if rs.Compile().MatchHost("leak.example") || rs.Compile().MatchIP(netip.MustParseAddr("10.0.0.1")) {
				t.Fatalf("non-strict Parse(%s) accepted partial rule", tc.name)
			}
		})
	}
}

func TestCanonicalJSONRejectsUnknownAndTrailing(t *testing.T) {
	if _, _, err := Parse(strings.NewReader(`{"host_exact":["a.example"],"unknown":1}`), FormatCanonicalJSON, ParseOptions{Strict: true}); err == nil {
		t.Fatal("expected unknown field error in canonical json")
	}
	if _, _, err := Parse(strings.NewReader(`{"host_exact":["a.example"]}{}`), FormatCanonicalJSON, ParseOptions{Strict: true}); err == nil {
		t.Fatal("expected trailing data error in canonical json")
	}
}

func TestIPSetMappedIPv6ShortPrefix(t *testing.T) {
	rs := &RuleSet{}
	if err := rs.AddIPCIDR("::ffff:10.0.0.1/80"); err != nil {
		t.Fatalf("AddIPCIDR: %v", err)
	}
	m := rs.Compile()
	if m.MatchIP(netip.MustParseAddr("1.2.3.4")) {
		t.Fatal("::ffff:10.0.0.1/80 must never match arbitrary IPv4 1.2.3.4")
	}
	if !m.MatchIP(netip.MustParseAddr("::1")) || !m.MatchIP(netip.MustParseAddr("::ffff:10.0.0.1")) {
		t.Fatal("expected ::/80 to match ::1 and ::ffff:10.0.0.1")
	}
	if m.MatchIP(netip.MustParseAddr("2001:db8::1")) {
		t.Fatal("unexpected match for 2001:db8::1")
	}
}

func FuzzIPSetMatchesLinearReference(f *testing.F) {
	prefixes := []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/24"),
		netip.MustParsePrefix("10.0.1.0/24"),
		netip.MustParsePrefix("192.0.2.128/25"),
		netip.MustParsePrefix("::ffff:10.2.0.0/112"),
		netip.MustParsePrefix("::ffff:10.0.0.1/80"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
	set := CompileIPSet(prefixes)
	f.Add([]byte{10, 0, 0, 1})
	f.Add([]byte{1, 2, 3, 4})
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, 2, 0, 9})
	f.Add([]byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})
	f.Fuzz(func(t *testing.T, raw []byte) {
		var addr netip.Addr
		switch len(raw) {
		case 4:
			addr = netip.AddrFrom4([4]byte(raw))
		case 16:
			addr = netip.AddrFrom16([16]byte(raw))
		default:
			return
		}
		want := false
		for _, p := range prefixes {
			m := p.Masked()
			if m.Addr().Is4In6() && m.Bits() >= 96 {
				v4p := netip.PrefixFrom(m.Addr().Unmap(), m.Bits()-96).Masked()
				if addr.Is4() && v4p.Contains(addr) || addr.Is4In6() && v4p.Contains(addr.Unmap()) {
					want = true
				}
			} else if m.Addr().Is4() {
				if addr.Is4() && m.Contains(addr) || addr.Is4In6() && m.Contains(addr.Unmap()) {
					want = true
				}
			} else if addr.Is6() && m.Contains(addr) {
				want = true
			}
		}
		if got := set.Contains(addr); got != want {
			t.Errorf("IPSet.Contains(%s) = %v, want %v", addr, got, want)
		}
	})
}

func BenchmarkMatcherHostAndIP(b *testing.B) {
	rs := &RuleSet{}
	for i := range 10000 {
		rs.AddHostSuffixInclusive(fmt.Sprintf("zone-%d.local", i))
	}
	for i := range 4096 {
		_ = rs.AddIPCIDR(fmt.Sprintf("10.%d.%d.0/24", (i>>8)&0xff, i&0xff))
	}
	m := rs.Compile()
	v4 := netip.MustParseAddr("10.8.42.99")

	b.Run("MatchHost_Hit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.MatchHost("a.b.zone-4242.local")
		}
	})
	b.Run("MatchIP_Hit", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = m.MatchIP(v4)
		}
	})
}

func TestStrictAutoRejectsBrokenJSON(t *testing.T) {
	for _, s := range []string{`{"host_exact":["svc.example"]}{}`, `{"rules":[`, `{"version":2,"rules":[]}x`} {
		for _, f := range []Format{FormatAuto, FormatCanonicalJSON, FormatSingBox} {
			if rs, rep, err := Parse(strings.NewReader(s), f, ParseOptions{Strict: true}); err == nil || rs != nil || rep != nil {
				t.Errorf("format %s accepted %q", f, s)
			}
		}
	}
}

func TestCanonicalEntryOptions(t *testing.T) {
	for _, f := range []Format{FormatAuto, FormatCanonicalJSON} {
		opts := ParseOptions{Strict: true, AllowKeywords: true, MaxKeywords: 1}
		rs, rep, err := Parse(strings.NewReader(`{"host_keywords":["one"]}`), f, opts)
		if err != nil || rep.Added != 1 || !rs.Compile().MatchHost("one.example") {
			t.Errorf("keyword at limit: %+v %v", rep, err)
		}
		for _, tc := range []struct {
			input string
			allow bool
			added int
		}{
			{`{"host_exact":["ok.example","bad name"]}`, false, 1},
			{`{"host_subdomain":["*.invalid"]}`, false, 0},
			{`{"host_keywords":["service"]}`, false, 0},
			{`{"host_keywords":[""]}`, true, 0},
			{`{"host_keywords":["one","two"]}`, true, 1},
		} {
			opt := ParseOptions{Strict: true, AllowKeywords: tc.allow, MaxKeywords: 1}
			if _, _, err := Parse(strings.NewReader(tc.input), f, opt); err == nil {
				t.Errorf("accepted %s", tc.input)
			}
			opt.Strict = false
			rs, rep, err := Parse(strings.NewReader(tc.input), f, opt)
			if err != nil || rep.Added != tc.added || len(rep.Skipped) != 1 || rs.Compile().MatchHost("two.service") {
				t.Errorf("%s: report %+v, err %v", tc.input, rep, err)
			}
		}
	}
}

func TestCanonicalInvalidCIDRStrictAndSkip(t *testing.T) {
	input := `{"host_exact":["svc.example"],"ip_cidrs":["10.0.0.0/8","bad-cidr","2001:db8::/32"]}`
	for _, format := range []Format{FormatAuto, FormatCanonicalJSON} {
		t.Run(string(format), func(t *testing.T) {
			if rs, rep, err := Parse(strings.NewReader(input), format, ParseOptions{Strict: true}); err == nil || rs != nil || rep != nil {
				t.Fatalf("strict parse = %+v, %+v, %v; want rejection", rs, rep, err)
			}
			rs, rep, err := Parse(strings.NewReader(input), format, ParseOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Added != 3 || len(rep.Skipped) != 1 || rep.Skipped[0].Raw != "bad-cidr" ||
				!strings.Contains(rep.Skipped[0].Reason, "ip_cidrs[1]") {
				t.Fatalf("unexpected report: %+v", rep)
			}
			m := rs.Compile()
			if !m.MatchHost("svc.example") || !m.MatchIP(netip.MustParseAddr("10.2.3.4")) ||
				!m.MatchIP(netip.MustParseAddr("2001:db8::1")) || m.MatchIP(netip.MustParseAddr("11.2.3.4")) {
				t.Fatal("valid rules lost or unexpected IP matched")
			}
		})
	}
}

func TestAutoLateClashDirective(t *testing.T) {
	for _, n := range []int{0, 15, 16, 100} {
		src := strings.Repeat("a.example\n", n) + "DOMAIN-SUFFIX,b.example\n"
		rs, rep, err := Parse(strings.NewReader(src), FormatAuto, ParseOptions{Strict: true})
		if err != nil || rep.Format != FormatClashClassical {
			t.Errorf("line %d: %+v %v", n+1, rep, err)
			continue
		}
		m := rs.Compile()
		if !m.MatchHost("b.example") || !m.MatchHost("x.b.example") {
			t.Errorf("lost suffix at line %d", n+1)
		}
	}
}

func TestAutoMixedBareRules(t *testing.T) {
	for _, src := range []string{"a.example\n192.0.2.0/24", "192.0.2.0/24\na.example"} {
		rs, rep, err := Parse(strings.NewReader(src), FormatAuto, ParseOptions{Strict: true})
		if err != nil || rep.Format != FormatClashClassical || rep.Added != 2 {
			t.Fatalf("%q: %+v %v", src, rep, err)
		}
		m := rs.Compile()
		if !m.MatchHost("a.example") || !m.MatchIP(netip.MustParseAddr("192.0.2.1")) {
			t.Errorf("lost host or prefix in %q", src)
		}
	}
}

func TestSingBoxInvalidEntrySkipsEntireRule(t *testing.T) {
	for _, field := range []string{`"ip_cidr":["bad"]`, `"domain_suffix":["*"]`, `"domain_keyword":["one","two"]`, `"domain_keyword":[""]`} {
		raw := `{"version":2,"rules":[{"domain":["before.test"]},{"domain":["partial.test"],` + field + `},{"domain_keyword":["after"]}]}`
		opts := ParseOptions{AllowKeywords: true, MaxKeywords: 1}
		rs, rep, err := Parse(strings.NewReader(raw), FormatSingBox, opts)
		if err != nil || rep.Added != 2 || len(rep.Skipped) != 1 || rep.Skipped[0].Line != 2 {
			t.Errorf("%s: %+v %v", field, rep, err)
			continue
		}
		m := rs.Compile()
		if m.MatchHost("partial.test") || m.MatchHost("one.test") || !m.MatchHost("before.test") || !m.MatchHost("after.test") {
			t.Errorf("partial rule kept for %s", field)
		}
		opts.Strict = true
		if _, _, err := Parse(strings.NewReader(raw), FormatSingBox, opts); err == nil {
			t.Errorf("accepted %s", field)
		}
	}
}
