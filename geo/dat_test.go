package geo

import (
	"bytes"
	"encoding/binary"
	"errors"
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

func writeDat(t testing.TB, raw []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "geo.dat")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDatCountryIndex(t *testing.T) {
	// Interleaved and repeated codes. Longest prefix wins across countries,
	// and the last entry wins on equal prefixes. Membership is independent.
	entry := func(code, pfx string) []byte {
		return buildTestGeoIPDat(map[string][]netip.Prefix{code: {netip.MustParsePrefix(pfx)}})
	}
	raw := bytes.Join([][]byte{
		entry("CN", "10.0.0.0/8"),
		entry("private", "10.0.0.0/8"),
		entry("cn", "2001:db8::/32"),
		entry("JP", "10.1.0.0/16"),
		entry("JP", "10.2.0.0/16"),
		entry("cn", "10.2.0.0/16"),
	}, nil)
	path := writeDat(t, raw)
	for _, tc := range []struct {
		name   string
		wanted []string
		want   []string
	}{
		{"all", nil, []string{"CN", "JP", "CN", "CN"}},
		{"single", []string{"private", "cn"}, []string{"CN", "CN", "CN", "CN"}},
		{"named", []string{"private"}, []string{"", "", "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fromFile, err := LoadGeoIPFile(path, tc.wanted...)
			if err != nil {
				t.Fatal(err)
			}
			fromBytes, err := ParseGeoIP(raw, tc.wanted...)
			if err != nil {
				t.Fatal(err)
			}
			for _, db := range []*DB{fromFile, fromBytes} {
				for i, ip := range []string{"10.3.1.1", "10.1.2.3", "::ffff:10.2.2.3", "2001:db8::1"} {
					addr := netip.MustParseAddr(ip)
					if got := db.LookupCountry(addr); got != tc.want[i] || db.LookupLocation(addr).CountryCode != got {
						t.Fatalf("%s country %q, want %q", ip, got, tc.want[i])
					}
					if db.MatchCode(addr, " cN ") != (tc.name != "named") || db.MatchCode(addr, "Private") != (i < 3) {
						t.Fatalf("membership mismatch for %s", ip)
					}
				}
				if db.LookupCountry(netip.MustParseAddr("192.0.2.1")) != "" || db.MatchCode(netip.MustParseAddr("2001:db8::1%en0"), "cn") {
					t.Fatal("unexpected hit")
				}
			}
		})
	}
}

func TestDatMatchCodeAllocations(t *testing.T) {
	addr := netip.MustParseAddr("10.0.0.1")
	db, err := ParseGeoIP(buildTestGeoIPDat(map[string][]netip.Prefix{
		"CN":      {netip.MustParsePrefix("10.0.0.0/8")},
		"PRIVATE": {netip.MustParsePrefix("10.0.0.0/8")},
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{"cn", "CN", "pRiVaTe", "private", " private ", "absent"} {
		want := tag != "absent"
		if n := testing.AllocsPerRun(1000, func() {
			if db.MatchCode(addr, tag) != want {
				t.Fatalf("MatchCode(%q)", tag)
			}
		}); n != 0 {
			t.Errorf("%q: %.1f allocs, want zero", tag, n)
		}
	}
}

func TestGeoIPReverseMatch(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.1")
	record := appendProtoVarint(appendProtoBytes(nil, 1, ip.AsSlice()), 2, 24)
	// Real protobuf may put reverse_match after all CIDRs.
	group := appendProtoBytes(appendProtoBytes(nil, 1, []byte("JP")), 2, record)
	for _, v := range []uint64{0, 1, 2} {
		raw := appendProtoBytes(nil, 1, appendProtoVarint(slices.Clone(group), 3, v))
		path := writeDat(t, raw)
		var seen int
		streamErr := StreamGeoIPFile(path, nil, func(string, netip.Prefix) { seen++ })
		db, parseErr := ParseGeoIP(raw)
		fileDB, fileErr := LoadGeoIPFile(path)
		wireErr := validateGeoIPDatWire(raw)
		validatorErr := validateProtoListFile(path, "geoip")
		if v == 0 {
			if streamErr != nil || seen != 1 || parseErr != nil || fileErr != nil || wireErr != nil || validatorErr != nil || !db.MatchCode(ip, "JP") || !fileDB.MatchCode(ip, "JP") {
				t.Fatalf("positive group not loaded: %v %v %v %v %v", streamErr, parseErr, fileErr, wireErr, validatorErr)
			}
			continue
		}
		for _, err := range []error{streamErr, parseErr, fileErr, wireErr, validatorErr} {
			if !errors.Is(err, ErrUnsupportedFormat) {
				t.Errorf("reverse=%d: %v", v, err)
			}
		}
		if seen != 0 {
			t.Fatal("callback emitted a positive prefix for reverse_match")
		}
		if _, err := LoadGeoIPFile(path, "CN"); err != nil {
			t.Fatalf("unselected reverse group: %v", err)
		}
	}
}

func TestDatMembershipOnly(t *testing.T) {
	pfx := netip.MustParsePrefix("192.0.2.0/24")
	addr := netip.MustParseAddr("192.0.2.1")
	raw := buildTestGeoIPDat(map[string][]netip.Prefix{"CN": {pfx}, "JP": {pfx}, "PRIVATE": {pfx}})
	path := writeDat(t, raw)
	for _, open := range []func(...OpenOption) (*DB, error){
		func(opts ...OpenOption) (*DB, error) { return OpenFile(path, opts...) },
		func(opts ...OpenOption) (*DB, error) { return OpenBytes(raw, opts...) },
	} {
		for _, tags := range [][]string{{"JP"}, {"CN", "JP"}} {
			opts := []OpenOption{WithWantedCodes(tags...), WithMembershipOnly()}
			db, err := open(opts...)
			if err != nil {
				t.Fatal(err)
			}
			if db.LookupCountry(addr) != "" || !db.LookupLocation(addr).IsZero() || !slices.Equal(db.Codes(), tags) || db.MatchCode(addr, "private") {
				t.Fatal("membership-only view is inconsistent")
			}
			for _, code := range tags {
				if !db.MatchCode(addr, code) || !slices.Equal(db.Prefixes(code), []netip.Prefix{pfx}) {
					t.Fatalf("lost %s membership", code)
				}
			}
			if db.dat.onlyTable != nil || db.dat.country != nil {
				t.Fatal("country lookup index was retained")
			}
		}
		db, err := open(WithWantedCodes("CN", "JP"))
		if err != nil || db.LookupCountry(addr) != "JP" || db.LookupLocation(addr).CountryCode != "JP" {
			t.Fatalf("default behavior changed: %v", err)
		}
	}

	t.Run("MMDB unaffected", func(t *testing.T) {
		data, _, jp, _, _, _ := buildCityData(t)
		mmdb := buildTestMMDB(t, 24, 4, []struct {
			prefix netip.Prefix
			offset int
		}{{pfx, jp}}, data, "GeoIP2-City")
		md, err := OpenBytes(mmdb, WithMembershipOnly())
		if err != nil || md.LookupCountry(addr) != "JP" || md.LookupLocation(addr).City != "Tokyo" {
			t.Fatalf("MMDB lost location: %v", err)
		}
	})
}
