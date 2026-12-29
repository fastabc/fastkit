package geo

import (
	"fmt"
	"net/netip"
	"testing"
)

// Deterministic fixtures exercise file filtering and nontrivial prefix sets
// even when a checkout has no locally installed databases.
func benchmarkDatFiles(b *testing.B) (string, string) {
	b.Helper()
	ips := make(map[string][]netip.Prefix)
	sites := make(map[string][]testSiteDomain)
	for i, tag := range []string{"CN", "JP", "PRIVATE"} {
		for j := range 4096 {
			addr := netip.AddrFrom4([4]byte{byte(10 + i), byte(j >> 7), byte(j << 1), 0})
			ips[tag] = append(ips[tag], netip.PrefixFrom(addr, 24))
			sites[tag] = append(sites[tag], testSiteDomain{DomainTypeRootDomain, fmt.Sprintf("d%d.%s.test", j, tag)})
		}
	}
	return writeDat(b, buildTestGeoIPDat(ips)), writeDat(b, buildTestGeoSiteDat(sites))
}

func BenchmarkDatFile(b *testing.B) {
	ip, site := benchmarkDatFiles(b)
	for _, tc := range []struct {
		name string
		tags []string
	}{
		{"country_and_named", []string{"cn", "private"}},
		{"two_countries", []string{"cn", "jp"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				db, err := LoadGeoIPFile(ip, tc.tags...)
				if err != nil || db.Metadata().CodeCount != 2 {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("two_countries_membership_only", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			db, err := OpenFile(ip, WithFormat(FormatGeoIPDat), WithWantedCodes("CN", "JP"), WithMembershipOnly())
			if err != nil || db.Metadata().CodeCount != 2 {
				b.Fatal(err)
			}
		}
	})
	b.Run("cn_cold", func(b *testing.B) {
		b.Cleanup(ClearPrefixCache)
		for b.Loop() {
			ClearPrefixCache()
			v, err := CNPrefixes(ip)
			if err != nil || len(v) != 4096 {
				b.Fatalf("prefixes=%d err=%v", len(v), err)
			}
		}
	})
	b.Run("site", func(b *testing.B) {
		for b.Loop() {
			db, err := LoadSiteFile(site, "cn", "jp")
			if err != nil || !db.Match("d42.cn.test", "cn") {
				b.Fatal(err)
			}
		}
	})
	b.Run("stream_site", func(b *testing.B) {
		wanted := map[string]struct{}{"cn": {}, "jp": {}}
		for b.Loop() {
			count := 0
			err := StreamGeoSiteFile(site, wanted, func(_ string, _ uint8, _ []byte) { count++ })
			if err != nil || count != 8192 {
				b.Fatalf("domains=%d err=%v", count, err)
			}
		}
	})
	for _, tc := range []struct{ kind, path string }{{"geoip", ip}, {"geosite", site}} {
		b.Run("validate_"+tc.kind, func(b *testing.B) {
			for b.Loop() {
				if err := validateProtoListFile(tc.path, tc.kind); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkDatMatchCodeCase(b *testing.B) {
	db, err := ParseGeoIP(buildTestGeoIPDat(map[string][]netip.Prefix{
		"CN":      {netip.MustParsePrefix("10.0.0.0/8")},
		"PRIVATE": {netip.MustParsePrefix("10.0.0.0/8")},
	}))
	if err != nil {
		b.Fatal(err)
	}
	addr := netip.MustParseAddr("10.1.2.3")
	for _, tag := range []string{"CN", "cn", "private", "Private", "absent"} {
		b.Run(tag, func(b *testing.B) {
			want := tag != "absent"
			for b.Loop() {
				if db.MatchCode(addr, tag) != want {
					b.Fatal(tag)
				}
			}
		})
	}
}

func BenchmarkLoadGeoIPPrefixes(b *testing.B) {
	ip, _ := benchmarkDatFiles(b)
	for b.Loop() {
		groups, err := LoadGeoIPPrefixes(ip, "CN", "JP")
		if err != nil || len(groups["CN"]) != 4096 || len(groups["JP"]) != 4096 {
			b.Fatalf("CN=%d JP=%d err=%v", len(groups["CN"]), len(groups["JP"]), err)
		}
	}
}
