package geo

import (
	"errors"
	"io"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"
)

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
