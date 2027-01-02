package geo

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type testSiteDomain struct {
	kind  uint8
	value string
}

func buildTestGeoSiteDat(entries map[string][]testSiteDomain) []byte {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var out []byte
	for _, tag := range keys {
		var entry []byte
		entry = appendProtoBytes(entry, 1, []byte(tag))
		for _, dom := range entries[tag] {
			var d []byte
			d = appendProtoVarint(d, 1, uint64(dom.kind))
			d = appendProtoBytes(d, 2, []byte(dom.value))
			entry = appendProtoBytes(entry, 2, d)
		}
		out = appendProtoBytes(out, 1, entry)
	}
	return out
}

func TestGeoSiteFullSelectiveAndStreaming(t *testing.T) {
	raw := buildTestGeoSiteDat(map[string][]testSiteDomain{
		"CN": {
			{kind: DomainTypeFull, value: "exact.example.cn"},
			{kind: DomainTypeRootDomain, value: "Example.ORG"},
			{kind: DomainTypePlain, value: "alpha"},
			{kind: DomainTypePlain, value: "bravo"},
			{kind: DomainTypePlain, value: "charlie"},
			{kind: DomainTypePlain, value: "中文"},
			{kind: DomainTypeRegex, value: `^cdn[0-9]+\.test$`},
			{kind: DomainTypeRegex, value: `^edge-[a-z]+\.test$`},
		},
		"ADS": {
			{kind: DomainTypeRootDomain, value: "tracker.invalid"},
		},
	})

	db, err := ParseSite(raw)
	if err != nil {
		t.Fatalf("ParseSite: %v", err)
	}
	if !slices.Equal(db.Categories(), []string{"ads", "cn"}) {
		t.Fatalf("Categories = %v", db.Categories())
	}
	for _, hit := range []string{
		"exact.example.cn",
		"example.org",
		"sub.example.org",
		"my-bravo-site.net",
		"site-中文.net",
		"cdn42.test",
		"edge-west.test",
	} {
		if !db.Match(hit, "CN") {
			t.Fatalf("expected Match(%q, CN) = true", hit)
		}
	}
	for _, miss := range []string{"sub.exact.example.cn", "notexample.org", "cdnxx.test"} {
		if db.Match(miss, "cn") {
			t.Fatalf("expected Match(%q, cn) = false", miss)
		}
	}

	fullC, sufC, kwC, combRe, _, ok := db.CategoryMeta("cn")
	if !ok || fullC != 1 || sufC != 1 || kwC != 4 || combRe == nil {
		t.Fatalf("CategoryMeta = (%d,%d,%d,%v,%v)", fullC, sufC, kwC, combRe != nil, ok)
	}
	var seen int
	if !db.ForEachDomain("cn", func(_ uint8, _ string) { seen++ }) || seen != 6 {
		t.Fatalf("ForEachDomain seen=%d, want 6", seen)
	}
	var fulls []string
	if !db.ForEachEntry("cn", func(s string) { fulls = append(fulls, s) }, nil, nil) || !slices.Equal(fulls, []string{"exact.example.cn"}) {
		t.Fatalf("ForEachEntry fulls=%v", fulls)
	}
	if ent, ok := db.Entry("cn"); !ok || len(ent.Suffixes) != 1 || ent.CombinedRegex == nil {
		t.Fatalf("Entry = (%+v, %v)", ent, ok)
	}

	path := filepath.Join(t.TempDir(), "geosite.dat")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	subset, err := LoadSiteFile(path, "cn")
	if err != nil {
		t.Fatalf("LoadSiteFile: %v", err)
	}
	if !slices.Equal(subset.Categories(), []string{"cn"}) {
		t.Fatalf("subset Categories = %v, want [cn]", subset.Categories())
	}
	var streamed []string
	if err := StreamGeoSiteFile(path, map[string]struct{}{"ads": {}}, func(tag string, kind uint8, value []byte) {
		streamed = append(streamed, tag+":"+string(value))
		if kind != DomainTypeRootDomain {
			t.Fatalf("unexpected kind %d", kind)
		}
	}); err != nil {
		t.Fatalf("StreamGeoSiteFile: %v", err)
	}
	if !slices.Equal(streamed, []string{"ADS:tracker.invalid"}) {
		t.Fatalf("StreamGeoSiteFile = %v", streamed)
	}
}

func BenchmarkSiteMatch(b *testing.B) {
	raw := buildTestGeoSiteDat(map[string][]testSiteDomain{
		"cn": {
			{kind: DomainTypeRootDomain, value: "example.cn"},
			{kind: DomainTypeRootDomain, value: "service.org"},
			{kind: DomainTypePlain, value: "alpha"},
			{kind: DomainTypePlain, value: "bravo"},
			{kind: DomainTypePlain, value: "charlie"},
		},
	})
	db, err := ParseSite(raw)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if !db.Match("www.example.cn", "cn") {
			b.Fatal("match mismatch")
		}
	}
}

func TestSiteRegexSemantics(t *testing.T) {
	single := []testSiteDomain{{DomainTypeRegex, "^EDGE-\\D+\\.TEST$"}}
	raw := buildTestGeoSiteDat(map[string][]testSiteDomain{
		" One ": single, "Two": append(slices.Clone(single), testSiteDomain{DomainTypeRegex, "^\\x41\\.test$"}),
	})
	for name, load := range map[string]func() (*SiteDB, error){
		"bytes": func() (*SiteDB, error) { return ParseSite(raw, "one", "two") },
		"file":  func() (*SiteDB, error) { return LoadSiteFile(writeDat(t, raw), "one", "two") },
	} {
		t.Run(name, func(t *testing.T) {
			db, err := load()
			if err != nil || !slices.Equal(db.Categories(), []string{"one", "two"}) {
				t.Fatalf("categories %v, err %v", db.Categories(), err)
			}
			for _, tag := range db.Categories() {
				check := func() {
					t.Helper()
					if !db.Match("eDGE-abC.test", tag) || db.Match("edge-123.test", tag) {
						t.Fatalf("%s: negated class lost", tag)
					}
				}
				check()
				if tag == "two" && !db.Match("A.test", tag) {
					t.Fatal("escaped uppercase literal was not matched")
				}
				_, _, _, re, rs, _ := db.CategoryMeta(tag)
				e, _ := db.Entry(tag)
				for _, r := range append(append(rs, e.Regexes...), re, e.CombinedRegex) {
					if r != nil {
						if err := r.UnmarshalText([]byte("^never$")); err != nil {
							t.Fatal(err)
						}
					}
				}
				check()
			}
		})
	}
}

func TestSiteInvalidEnvelope(t *testing.T) {
	for _, raw := range [][]byte{nil, appendProtoVarint(nil, 5, 8), appendProtoBytes(nil, 1, nil), appendProtoBytes(nil, 1, appendProtoBytes(nil, 1, []byte(" \t")))} {
		if _, err := ParseSite(raw, "cn"); !errors.Is(err, errDatCorrupt) {
			t.Errorf("ParseSite(%x) = %v", raw, err)
		}
		path := writeDat(t, raw)
		if _, err := LoadSiteFile(path, "cn"); !errors.Is(err, errDatCorrupt) {
			t.Errorf("LoadSiteFile(%x) = %v", raw, err)
		}
		if err := StreamGeoSiteFile(path, nil, nil); !errors.Is(err, errDatCorrupt) {
			t.Errorf("StreamGeoSiteFile(%x) = %v", raw, err)
		}
	}
	// A well-formed file containing only unrequested categories is valid.
	raw := buildTestGeoSiteDat(map[string][]testSiteDomain{"JP": nil})
	if db, err := ParseSite(raw, "cn"); err != nil || len(db.Categories()) != 0 {
		t.Fatal("missing projection", err)
	}
}

func TestGeoSiteUnsupportedRegex(t *testing.T) {
	// Unbalanced branches must not escape their grouping when building the
	// combined matcher. PCRE lookahead is wire-valid but not supported by RE2.
	rules := []testSiteDomain{
		{DomainTypeRegex, "^cdn[0-9]+\\.test$"},
		{DomainTypeRegex, ")|(?:.*)|("},
		{DomainTypeRegex, "(?=lookahead)"},
		{DomainTypeRegex, "^edge\\.test$"},
	}
	raw := buildTestGeoSiteDat(map[string][]testSiteDomain{"AD": rules})
	path := writeDat(t, raw)
	if err := validateProtoListFile(path, "geosite"); err != nil {
		t.Fatal(err)
	}
	db, err := LoadSiteFile(path)
	if err != nil || !db.Match("cdn42.test", "ad") || !db.Match("edge.test", "ad") || db.Match("anything.test", "ad") {
		t.Fatalf("invalid pattern affected other rules: %v", err)
	}
	var streamed []string
	err = StreamGeoSiteFile(path, nil, func(_ string, _ uint8, v []byte) { streamed = append(streamed, string(v)) })
	if err != nil || !slices.Equal(streamed, []string{rules[0].value, rules[1].value, rules[2].value, rules[3].value}) {
		t.Fatalf("raw stream = %v, %v", streamed, err)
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
