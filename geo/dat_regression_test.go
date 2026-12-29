package geo

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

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

func TestStreamSkipBounds(t *testing.T) {
	wanted := map[string]struct{}{"keep": {}}
	first := buildTestGeoSiteDat(map[string][]testSiteDomain{"KEEP": {{DomainTypeFull, "first.test"}}})
	skip := appendProtoBytes(nil, 1, []byte("skip"))
	skip = appendProtoBytes(skip, 3, make([]byte, 40<<10))
	raw := appendProtoBytes(first, 1, skip)
	t.Run("truncate during callback", func(t *testing.T) {
		path := writeDat(t, raw)
		err := StreamGeoSiteFile(path, wanted, func(_ string, _ uint8, _ []byte) {
			if err := os.Truncate(path, int64(len(raw)-1)); err != nil {
				t.Fatal(err)
			}
		})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("truncated tail: %v", err)
		}
	})
	t.Run("truncated before read", func(t *testing.T) {
		for _, blob := range [][]byte{raw[:len(raw)-1], {0x1a, 2, 1}, {0x1d, 1}, {0x19, 1}} {
			err := StreamGeoSiteFile(writeDat(t, blob), wanted, nil)
			if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, errDatCorrupt) {
				t.Fatalf("truncated span: %v", err)
			}
		}
	})
	t.Run("skip without materializing", func(t *testing.T) {
		path := writeDat(t, nil)
		f, err := os.OpenFile(path, os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = f.Close() }()
		n := uint64(maxDatEntryBytes) + 1
		head := binary.AppendUvarint([]byte{0x0a}, n)
		start := len(head)
		head = appendProtoBytes(head, 1, []byte("skip"))
		head = binary.AppendUvarint(append(head, 0x1a), n-uint64(len(head)-start)-5)
		if _, err := f.Write(head); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(first, int64(start)+int64(n)); err != nil {
			t.Fatal(err)
		}
		db, err := LoadSiteFile(path, "keep")
		if err != nil || !db.Match("first.test", "keep") {
			t.Fatalf("following entry missing: %v", err)
		}
		if _, err := LoadSiteFile(path, "skip"); !errors.Is(err, errDatCorrupt) {
			t.Fatalf("materialized oversized entry: %v", err)
		}
	})
}

func TestStreamSiteValues(t *testing.T) {
	raw := buildTestGeoSiteDat(map[string][]testSiteDomain{"CN": {{DomainTypeFull, "  First.Test\t"}, {DomainTypePlain, "  "}}})
	var values []string
	err := StreamGeoSiteFile(writeDat(t, raw), map[string]struct{}{"cn": {}}, func(tag string, _ uint8, v []byte) { values = append(values, tag+"/"+string(v)) })
	if err != nil || !slices.Equal(values, []string{"CN/First.Test"}) {
		t.Fatalf("got %v, %v", values, err)
	}
}

func TestPrefixCacheAtomicReplacement(t *testing.T) {
	t.Cleanup(ClearPrefixCache)
	db := func(p string) []byte {
		return buildTestGeoIPDat(map[string][]netip.Prefix{"CN": {netip.MustParsePrefix(p)}})
	}
	path := writeDat(t, db("10.0.0.0/8"))
	stamp := time.Unix(1700000000, 0)
	for i, p := range []string{"10.0.0.0/8", "11.0.0.0/8"} {
		tmp := path + ".next"
		if err := os.WriteFile(tmp, db(p), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(tmp, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
		got, err := CNPrefixes(path)
		if err != nil || len(got) != 1 || got[0].String() != p {
			t.Fatalf("generation %d: %v, %v", i, got, err)
		}
	}
}

func TestLoadGeoIPPrefixes(t *testing.T) {
	raw := buildTestGeoIPDat(map[string][]netip.Prefix{
		"cn":      {netip.MustParsePrefix("192.0.2.0/25"), netip.MustParsePrefix("192.0.2.32/27")},
		"JP":      {netip.MustParsePrefix("2001:db8::/49"), netip.MustParsePrefix("2001:db8:0:8000::/49")},
		"PRIVATE": {netip.MustParsePrefix("10.0.0.0/8")},
	})
	// A second group for the same country must participate in coalescing.
	raw = append(raw, buildTestGeoIPDat(map[string][]netip.Prefix{
		"CN": {netip.MustParsePrefix("192.0.2.128/25")},
	})...)
	path := writeDat(t, raw)
	got, err := LoadGeoIPPrefixes(path, " cn ", "CN", "jp", "absent")
	if err != nil || len(got) != 2 || !slices.Equal(got["CN"], []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")}) ||
		!slices.Equal(got["JP"], []netip.Prefix{netip.MustParsePrefix("2001:db8::/48")}) {
		t.Fatalf("selected groups = %v, %v", got, err)
	}
	got["CN"][0] = netip.Prefix{}
	all, err := LoadGeoIPPrefixes(path)
	if err != nil || len(all) != 3 || !all["CN"][0].IsValid() {
		t.Fatalf("all groups = %v, %v", all, err)
	}
	if partial, err := LoadGeoIPPrefixes(writeDat(t, raw[:len(raw)-1]), "private"); !errors.Is(err, io.ErrUnexpectedEOF) || partial != nil {
		t.Fatalf("partial result %v, %v", partial, err)
	}
}

func TestDatCIDRWireForms(t *testing.T) {
	ip := func(s string) []byte { return appendProtoBytes(nil, 1, netip.MustParseAddr(s).AsSlice()) }
	for _, tc := range []struct {
		name   string
		record []byte
		want   string
	}{
		{"default_v4", ip("0.0.0.0"), "0.0.0.0/0"},
		{"default_v6", ip("::"), "::/0"},
		{"reordered", append(appendProtoVarint(nil, 2, 24), ip("10.1.2.3")...), "10.1.2.0/24"},
		{"extended", appendProtoBytes(appendProtoVarint(ip("10.1.2.3"), 2, 24), 3, []byte("ext")), "10.1.2.0/24"},
		{"ipv6_128", appendProtoVarint(ip("2001:db8::1"), 2, 128), "2001:db8::1/128"},
		{"mapped", appendProtoVarint(ip("::ffff:192.0.2.3"), 2, 120), "192.0.2.0/24"},
		{"mapped_short", appendProtoVarint(ip("::ffff:192.0.2.3"), 2, 24), ""},
		{"missing_mask", ip("192.0.2.1"), ""},
		{"oversized_mask", appendProtoVarint(ip("192.0.2.1"), 2, 33), ""},
		{"truncated_mask", append(ip("192.0.2.1"), 0x10, 0x80), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := groupRecord(tc.record)
			_, wireErr := checkedDatRecord(t, raw, "geoip")
			db, err := ParseGeoIP(raw)
			if tc.want == "" {
				if err == nil || wireErr == nil || validateGeoIPDatWire(raw) == nil {
					t.Fatalf("accepted invalid CIDR, parse=%v validate=%v", err, wireErr)
				}
				return
			}
			if err != nil || wireErr != nil || validateGeoIPDatWire(raw) != nil || !slices.Equal(db.Prefixes("test"), []netip.Prefix{netip.MustParsePrefix(tc.want)}) {
				t.Fatalf("got %v, %v, %v", db.Prefixes("test"), err, wireErr)
			}
		})
	}
}

func groupRecord(record []byte) []byte {
	entry := appendProtoBytes(nil, 1, []byte("TEST"))
	return appendProtoBytes(nil, 1, appendProtoBytes(entry, 2, record))
}

func checkedDatRecord(t *testing.T, raw []byte, kind string) (string, error) {
	t.Helper()
	path := writeDat(t, raw)
	return path, validateProtoListFile(path, kind)
}

func TestDatSiteWireForms(t *testing.T) {
	value := appendProtoBytes(nil, 2, []byte("Example.org"))
	for _, tc := range []struct {
		name    string
		record  []byte
		want    uint8
		invalid bool
	}{
		{"plain_zero_omitted", value, DomainTypePlain, false},
		{"reordered", appendProtoVarint(slices.Clone(value), 1, uint64(DomainTypeFull)), DomainTypeFull, false},
		{"with_attributes", appendProtoBytes(append(appendProtoVarint(nil, 1, 2), value...), 3, make([]byte, 40<<10)), DomainTypeRootDomain, false},
		{"invalid_type", append(appendProtoVarint(nil, 1, 259), value...), 0, true},
		{"truncated_value", []byte{8, 3, 18, 12, 'a'}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := groupRecord(tc.record)
			path, validErr := checkedDatRecord(t, raw, "geosite")
			var n int
			err := StreamGeoSiteFile(path, nil, func(tag string, kind uint8, v []byte) {
				if kind != tc.want || tag != "TEST" || string(v) != "Example.org" {
					t.Fatalf("callback %q %d %q", tag, kind, v)
				}
				n++
			})
			db, parseErr := ParseSite(raw)
			if tc.invalid {
				if validErr == nil || err == nil || parseErr == nil || n != 0 {
					t.Fatalf("accepted invalid domain, validate=%v stream=%v parse=%v callbacks=%d", validErr, err, parseErr, n)
				}
			} else if validErr != nil || err != nil || parseErr != nil || n != 1 || !db.Match("example.org", "test") {
				t.Fatalf("validate=%v stream=%v parse=%v callbacks=%d", validErr, err, parseErr, n)
			}
		})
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

func TestAutoFormatSkipsOversizedGeoIPGroup(t *testing.T) {
	groupLen := uint64(maxDatEntryBytes) + 1
	header := binary.AppendUvarint([]byte{0x0a}, groupLen)
	if DetectFormat(header) != "" {
		t.Fatal("a declared group outside the input is not a plausible DAT")
	}
	path := writeDat(t, nil)
	f, err := os.OpenFile(path, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	code := appendProtoBytes(nil, 1, []byte("SKIP"))
	// A four-byte length and a one-byte tag precede the sparse extension.
	body := binary.AppendUvarint(append(code, 0x22), groupLen-uint64(len(code))-5)
	if _, err := f.Write(append(slices.Clone(header), body...)); err != nil {
		t.Fatal(err)
	}
	keep := buildTestGeoIPDat(map[string][]netip.Prefix{"JP": {netip.MustParsePrefix("192.0.2.0/24")}})
	if _, err := f.WriteAt(keep, int64(len(header))+int64(groupLen)); err != nil {
		t.Fatal(err)
	}
	db, err := OpenFile(path, WithWantedCodes("JP"))
	if err != nil || !db.MatchCode(netip.MustParseAddr("192.0.2.1"), "JP") {
		t.Fatalf("auto/selective open: %v", err)
	}
	if _, err := OpenFile(path, WithWantedCodes("SKIP")); !errors.Is(err, errDatCorrupt) {
		t.Fatalf("materialized group: %v", err)
	}
	if err := validateProtoListFile(path, "geoip"); !errors.Is(err, errDatCorrupt) {
		t.Fatalf("full file validation: %v", err)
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

func TestProviderSameStampAtomicReplacement(t *testing.T) {
	before := netip.MustParsePrefix("192.0.2.0/24")
	after := netip.MustParsePrefix("198.0.2.0/24")
	dat := func(pfx netip.Prefix) []byte {
		return buildTestGeoIPDat(map[string][]netip.Prefix{"CN": {pfx}})
	}
	first, second := dat(before), dat(after)
	if len(first) != len(second) {
		t.Fatal("fixture sizes differ")
	}
	path := writeDat(t, first)
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	p, err := NewProvider(ProviderConfig{Path: path, DisableWatch: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	if !p.MatchCode(before.Addr(), "CN") || p.MatchCode(after.Addr(), "CN") {
		t.Fatal("wrong initial snapshot")
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, second, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	if reloaded, err := p.Reload(t.Context()); err != nil || !reloaded {
		t.Fatalf("replacement not detected: %v, %v", reloaded, err)
	}
	if !p.MatchCode(after.Addr(), "CN") || p.MatchCode(before.Addr(), "CN") {
		t.Fatal("wrong replacement snapshot")
	}
	if reloaded, err := p.Reload(t.Context()); err != nil || reloaded {
		t.Fatalf("unchanged snapshot reloaded: %v,%v", reloaded, err)
	}
}
