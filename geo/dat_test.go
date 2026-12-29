package geo

import (
	"encoding/binary"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func appendProtoBytes(dst []byte, fieldNum uint64, payload []byte) []byte {
	dst = binary.AppendUvarint(dst, (fieldNum<<3)|wireBytes)
	dst = binary.AppendUvarint(dst, uint64(len(payload)))
	return append(dst, payload...)
}

func appendProtoVarint(dst []byte, fieldNum uint64, v uint64) []byte {
	dst = binary.AppendUvarint(dst, (fieldNum<<3)|wireVarint)
	return binary.AppendUvarint(dst, v)
}

func buildTestGeoIPDat(entries map[string][]netip.Prefix) []byte {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var out []byte
	for _, code := range keys {
		var entry []byte
		entry = appendProtoBytes(entry, 1, []byte(code))
		for _, pfx := range entries[code] {
			pfx = pfx.Masked()
			var cidr []byte
			if pfx.Addr().Is4() {
				a4 := pfx.Addr().As4()
				cidr = appendProtoBytes(cidr, 1, a4[:])
			} else {
				a16 := pfx.Addr().As16()
				cidr = appendProtoBytes(cidr, 1, a16[:])
			}
			cidr = appendProtoVarint(cidr, 2, uint64(pfx.Bits()))
			entry = appendProtoBytes(entry, 2, cidr)
		}
		out = appendProtoBytes(out, 1, entry)
	}
	return out
}

func TestGeoIPDatFullAndSelectiveStreaming(t *testing.T) {
	raw := buildTestGeoIPDat(map[string][]netip.Prefix{
		"CN": {
			netip.MustParsePrefix("114.114.114.0/24"),
			netip.MustParsePrefix("2400:3200::/32"),
		},
		"US": {
			netip.MustParsePrefix("8.8.8.0/24"),
			netip.MustParsePrefix("203.0.113.0/24"),
		},
		"PRIVATE": {
			netip.MustParsePrefix("10.0.0.0/8"),
			netip.MustParsePrefix("203.0.113.0/24"), // overlapping non-ISO tag must not pollute LookupCountry
		},
		"CLOUDFLARE": {
			netip.MustParsePrefix("1.1.1.0/24"),
		},
	})

	if got := DetectFormat(raw); got != FormatGeoIPDat {
		t.Fatalf("DetectFormat = %q, want dat", got)
	}

	db, err := OpenBytes(raw)
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	if !slices.Equal(db.Codes(), []string{"CLOUDFLARE", "CN", "PRIVATE", "US"}) {
		t.Fatalf("Codes = %v", db.Codes())
	}
	if got := db.LookupCountry(netip.MustParseAddr("114.114.114.114")); got != "CN" {
		t.Fatalf("LookupCountry(CN v4) = %q", got)
	}
	if got := db.LookupCountry(netip.MustParseAddr("2400:3200::1")); got != "CN" {
		t.Fatalf("LookupCountry(CN v6) = %q", got)
	}
	if got := db.LookupCountry(netip.MustParseAddr("203.0.113.42")); got != "US" {
		t.Fatalf("LookupCountry overlapping PRIVATE/US = %q, want US", got)
	}
	if got := db.LookupCountry(netip.MustParseAddr("1.1.1.1")); got != "" {
		t.Fatalf("LookupCountry non-ISO CLOUDFLARE = %q, want empty", got)
	}
	if !db.MatchCode(netip.MustParseAddr("1.1.1.1"), "cloudflare") {
		t.Fatal("MatchCode(cloudflare) returned false")
	}
	if !db.MatchCode(netip.MustParseAddr("10.1.2.3"), "PRIVATE") {
		t.Fatal("MatchCode(PRIVATE) returned false")
	}
	if pfxs := db.Prefixes("CN"); len(pfxs) != 2 {
		t.Fatalf("Prefixes(CN) = %v, want 2 entries", pfxs)
	}

	path := filepath.Join(t.TempDir(), "geoip.dat")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	subset, err := OpenFile(path, WithWantedCodes("cn", "private"))
	if err != nil {
		t.Fatalf("OpenFile selective: %v", err)
	}
	if !slices.Equal(subset.Codes(), []string{"CN", "PRIVATE"}) {
		t.Fatalf("selective Codes = %v, want [CN PRIVATE]", subset.Codes())
	}
	if !subset.MatchCode(netip.MustParseAddr("114.114.114.1"), "CN") {
		t.Fatal("selective CN match failed")
	}
	if subset.MatchCode(netip.MustParseAddr("8.8.8.8"), "US") || subset.LookupCountry(netip.MustParseAddr("8.8.8.8")) != "" {
		t.Fatal("skipped tag US must not be loaded")
	}

	// StreamGeoIPFile + CNPrefixes / CountryPrefixes / ClearPrefixCache.
	var streamed []netip.Prefix
	if err := StreamGeoIPFile(path, map[string]struct{}{"cn": {}}, func(_ string, pfx netip.Prefix) {
		streamed = append(streamed, pfx)
	}); err != nil {
		t.Fatalf("StreamGeoIPFile: %v", err)
	}
	if len(streamed) != 2 {
		t.Fatalf("StreamGeoIPFile got %d prefixes, want 2", len(streamed))
	}
	ClearPrefixCache()
	cn, err := CNPrefixes(path)
	if err != nil || len(cn) != 2 {
		t.Fatalf("CNPrefixes = (%v, %v)", cn, err)
	}
	cn[0] = netip.Prefix{}
	cnAgain, err := CNPrefixes(path)
	if err != nil || !cnAgain[0].IsValid() {
		t.Fatalf("CNPrefixes cache returned non-defensive slice: %v %v", cnAgain, err)
	}
	ClearPrefixCache()
}

func TestGeoIPDatRejectsCorruptWire(t *testing.T) {
	if _, err := OpenBytes([]byte{0x00, 0x01}, WithFormat(FormatGeoIPDat)); err == nil {
		t.Fatal("expected error for zero field number")
	}
	if _, err := OpenBytes([]byte{0x0a, 0x10, 0x01}, WithFormat(FormatGeoIPDat)); err == nil {
		t.Fatal("expected error for truncated entry")
	}
	if err := validateGeoIPDatWire([]byte{0x0a, 0x02, 0x0a, 0x00}); err == nil {
		t.Fatal("expected error for empty country code")
	}
}

func TestParseClientIPAndNonPublic(t *testing.T) {
	for raw, want := range map[string]string{
		"203.0.113.10":            "203.0.113.10",
		"203.0.113.10:443":        "203.0.113.10",
		"203.0.113.10, 10.0.0.1":  "203.0.113.10",
		"198.51.100.0/24":         "198.51.100.0",
		"[2001:db8::1%eth0]:8443": "2001:db8::1",
		"::ffff:8.8.8.8":          "8.8.8.8",
	} {
		got, ok := ParseClientIP(raw)
		if !ok || got.String() != want {
			t.Fatalf("ParseClientIP(%q) = (%v, %v), want %s", raw, got, ok, want)
		}
	}
	if !IsNonPublicAddr(netip.MustParseAddr("10.0.0.1")) ||
		!IsNonPublicAddr(netip.MustParseAddr("100.64.0.1")) ||
		!IsNonPublicAddr(netip.MustParseAddr("203.0.113.1")) ||
		IsNonPublicAddr(netip.MustParseAddr("8.8.8.8")) {
		t.Fatal("IsNonPublicAddr classification mismatch")
	}
}

func BenchmarkDatLookupCountry(b *testing.B) {
	raw := buildTestGeoIPDat(map[string][]netip.Prefix{
		"CN": {netip.MustParsePrefix("114.114.114.0/24"), netip.MustParsePrefix("223.5.5.0/24")},
		"US": {netip.MustParsePrefix("8.8.8.0/24"), netip.MustParsePrefix("1.0.0.0/24")},
	})
	db, err := OpenBytes(raw)
	if err != nil {
		b.Fatal(err)
	}
	addr := netip.MustParseAddr("114.114.114.114")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if db.LookupCountry(addr) != "CN" {
			b.Fatal("lookup mismatch")
		}
	}
}

func BenchmarkDatMatchCode(b *testing.B) {
	raw := buildTestGeoIPDat(map[string][]netip.Prefix{
		"CN": {netip.MustParsePrefix("114.114.114.0/24"), netip.MustParsePrefix("223.5.5.0/24")},
	})
	db, err := OpenBytes(raw)
	if err != nil {
		b.Fatal(err)
	}
	addr := netip.MustParseAddr("114.114.114.114")
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !db.MatchCode(addr, "CN") {
			b.Fatal("match mismatch")
		}
	}
}
