package geo

import (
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
