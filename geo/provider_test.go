package geo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func gzipBytes(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func tarGzBytes(t *testing.T, name string, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{
		Name:     name,
		Mode:     0o644,
		Size:     int64(len(payload)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestProviderHotReloadCrossFormatAndLKG(t *testing.T) {
	data, usOff, jpOff, _, _, _ := buildCityData(t)
	mmdbUS := buildTestMMDB(t, 24, 6, []struct {
		prefix netip.Prefix
		offset int
	}{{netip.MustParsePrefix("203.0.113.0/24"), usOff}}, data, "DB-v1")
	mmdbJP := buildTestMMDB(t, 24, 6, []struct {
		prefix netip.Prefix
		offset int
	}{{netip.MustParsePrefix("203.0.113.0/24"), jpOff}}, data, "DB-v2")
	datFR := buildTestGeoIPDat(map[string][]netip.Prefix{
		"FR": {netip.MustParsePrefix("203.0.113.0/24")},
	})

	dbPath := filepath.Join(t.TempDir(), "geo.db")
	if err := os.WriteFile(dbPath, mmdbUS, 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := NewProvider(ProviderConfig{Path: dbPath, DisableWatch: true})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	defer func() { _ = p.Close() }()

	ip := netip.MustParseAddr("203.0.113.10")
	if got := p.LookupLocation(ip); got.CountryCode != "US" || got.City != "San Jose" {
		t.Fatalf("initial loc = %+v", got)
	}
	if reloaded, err := p.Reload(context.Background()); err != nil || reloaded {
		t.Fatalf("unchanged Reload = (%v, %v), want (false, nil)", reloaded, err)
	}

	// Concurrent readers while atomically swapping across formats and corrupt payloads.
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				_ = p.LookupLocation(ip)
				_ = p.MatchCode(ip, "JP")
			}
		}()
	}

	tmp := dbPath + ".tmp"
	writeAtomic := func(b []byte) {
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(2 * time.Second)
		_ = os.Chtimes(tmp, future, future)
		if err := os.Rename(tmp, dbPath); err != nil {
			t.Fatal(err)
		}
	}

	writeAtomic(mmdbJP)
	if reloaded, err := p.Reload(context.Background()); err != nil || !reloaded {
		t.Fatalf("MMDB->MMDB Reload = (%v, %v)", reloaded, err)
	}
	if got := p.LookupLocation(ip); got.CountryCode != "JP" || got.City != "Tokyo" {
		t.Fatalf("reloaded JP loc = %+v", got)
	}

	writeAtomic([]byte("corrupt-payload"))
	if reloaded, err := p.Reload(context.Background()); err == nil || reloaded {
		t.Fatalf("corrupt Reload = (%v, %v), want error", reloaded, err)
	}
	if got := p.LookupLocation(ip); got.CountryCode != "JP" {
		t.Fatalf("LKG lost after corrupt reload: %+v", got)
	}

	writeAtomic(datFR)
	if reloaded, err := p.Reload(context.Background()); err != nil || !reloaded {
		t.Fatalf("MMDB->DAT Reload = (%v, %v)", reloaded, err)
	}
	if got := p.LookupCountry(ip); got != "FR" {
		t.Fatalf("cross-format country = %q, want FR", got)
	}
	stop.Store(true)
	wg.Wait()
}

type rewriteTransport struct {
	baseURL string
	rt      http.RoundTripper
}

func (r rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = strings.TrimPrefix(r.baseURL, "http://")
	return r.rt.RoundTrip(clone)
}

func TestProviderUpdaterSourcesAndConditionalGET(t *testing.T) {
	data, usOff, _, _, _, _ := buildCityData(t)
	mmdbUS := buildTestMMDB(t, 24, 6, []struct {
		prefix netip.Prefix
		offset int
	}{{netip.MustParsePrefix("203.0.113.0/24"), usOff}}, data, "GeoLite2-City")
	gzMMDB := gzipBytes(t, mmdbUS)
	tgzMMDB := tarGzBytes(t, "GeoLite2-City_20261229/GeoLite2-City.mmdb", mmdbUS)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/free/dbip-city-lite-2026-12.mmdb.gz" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/free/dbip-city-lite-2026-11.mmdb.gz" {
			if r.Header.Get("If-None-Match") == `"v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			_, _ = w.Write(gzMMDB)
			return
		}
		if r.URL.Path == "/geoip/databases/GeoLite2-City/download" {
			user, pass, ok := r.BasicAuth()
			if !ok || user != "acct-1" || pass != "secret-key" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write(tgzMMDB)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	client := &http.Client{Transport: rewriteTransport{baseURL: srv.URL, rt: srv.Client().Transport}}
	dest := filepath.Join(t.TempDir(), "city.mmdb")
	p, err := NewProvider(ProviderConfig{
		Path:                dest,
		AllowMissingInitial: true,
		DisableWatch:        true,
		Update: &UpdateConfig{
			Source:     SourceDBIPCityLite,
			HTTPClient: client,
			Now:        func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) },
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	defer func() { _ = p.Close() }()

	res, err := p.UpdateNow(context.Background())
	if err != nil {
		t.Fatalf("UpdateNow DB-IP fallback: %v", err)
	}
	if !strings.Contains(res.UsedURL, "2026-11") || res.NotModified {
		t.Fatalf("unexpected UpdateResult: %+v", res)
	}
	if got := p.LookupLocation(netip.MustParseAddr("203.0.113.10")); got.City != "San Jose" {
		t.Fatalf("downloaded city = %+v", got)
	}

	res2, err := p.UpdateNow(context.Background())
	if err != nil || !res2.NotModified {
		t.Fatalf("conditional GET UpdateResult = (%+v, %v), want NotModified=true", res2, err)
	}

	keyFile := filepath.Join(t.TempDir(), "mm.key")
	if err := os.WriteFile(keyFile, []byte("secret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p2, err := NewProvider(ProviderConfig{
		Path:                filepath.Join(t.TempDir(), "mm.mmdb"),
		AllowMissingInitial: true,
		DisableWatch:        true,
		Update: &UpdateConfig{
			Source:         SourceMaxMindCity,
			AccountID:      "acct-1",
			LicenseKeyFile: keyFile,
			HTTPClient:     client,
		},
	})
	if err != nil {
		t.Fatalf("NewProvider MaxMind: %v", err)
	}
	defer func() { _ = p2.Close() }()

	if _, err := p2.UpdateNow(context.Background()); err != nil {
		t.Fatalf("UpdateNow MaxMind tar.gz: %v", err)
	}
	if got := p2.LookupLocation(netip.MustParseAddr("203.0.113.10")); got.CountryCode != "US" {
		t.Fatalf("maxmind loc = %+v", got)
	}
	if hits.Load() < 4 {
		t.Fatalf("expected >=4 HTTP calls, got %d", hits.Load())
	}
}

func TestProviderUpdaterMirrorFallbackAndSizeCap(t *testing.T) {
	datCN := buildTestGeoIPDat(map[string][]netip.Prefix{
		"CN": {netip.MustParsePrefix("114.114.114.0/24")},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad":
			http.Error(w, "boom", http.StatusBadGateway)
		case "/huge":
			_, _ = w.Write(bytes.Repeat([]byte("x"), 2048))
		case "/good.dat":
			_, _ = w.Write(datCN)
		}
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "geoip.dat")
	p, err := NewProvider(ProviderConfig{
		Path:                dest,
		Format:              FormatGeoIPDat,
		WantedCodes:         []string{"US"},
		AllowMissingInitial: true,
		DisableWatch:        true,
		Update: &UpdateConfig{
			Source:     SourceURL,
			URLs:       []string{srv.URL + "/bad", srv.URL + "/huge", srv.URL + "/good.dat"},
			MaxBytes:   1024,
			HTTPClient: srv.Client(),
		},
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	defer func() { _ = p.Close() }()

	res, err := p.UpdateNow(context.Background())
	if err != nil {
		t.Fatalf("UpdateNow mirror fallback: %v", err)
	}
	if !strings.HasSuffix(res.UsedURL, "/good.dat") {
		t.Fatalf("UsedURL = %q, want /good.dat", res.UsedURL)
	}
	// WantedCodes=["US"] filters loaded DB while full file wire validation succeeded.
	if p.Snapshot().Metadata().Format != FormatGeoIPDat || len(p.Codes()) != 0 {
		t.Fatalf("unexpected subset metadata=%+v codes=%v", p.Snapshot().Metadata(), p.Codes())
	}
}

func TestPresetsAndSupportedSources(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	sources := SupportedSources()
	if len(sources) < 15 {
		t.Fatalf("expected curated presets, got %d: %v", len(sources), sources)
	}
	for _, src := range sources {
		if !IsSupportedSource(src) {
			t.Fatalf("IsSupportedSource(%q) = false", src)
		}
		if src == SourceURL {
			continue
		}
		urls := PresetURLs(src, now)
		if len(urls) == 0 {
			t.Fatalf("PresetURLs(%q) returned empty slice", src)
		}
	}
	if IsSupportedSource("unknown-source") {
		t.Fatal("IsSupportedSource accepted unknown source")
	}
	dbip := PresetURLs(SourceDBIPCityLite, now)
	if len(dbip) != 2 || !strings.Contains(dbip[0], "2026-12") || !strings.Contains(dbip[1], "2026-11") {
		t.Fatalf("unexpected DB-IP URLs: %v", dbip)
	}
	// Returned slices must be defensive copies.
	urls := PresetURLs(SourceMetaCubeXLite, now)
	urls[0] = "mutated"
	if PresetURLs(SourceMetaCubeXLite, now)[0] == "mutated" {
		t.Fatal("PresetURLs returned non-defensive slice")
	}
	if !IsSupportedGeoIPSource(SourceDBIPCityLite) || IsSupportedGeoIPSource(SourceMetaCubeXSiteLite) {
		t.Fatal("GeoSite-only source must not be accepted as GeoIP Provider source")
	}
	if DetectDatEdition("https://testingcf.jsdelivr.net/gh/Loyalsoldier/v2ray-rules-dat@release/geoip.dat") != EditionLoyalsoldier {
		t.Fatal("DetectDatEdition mismatch")
	}
	if chain := ResolveGeoSiteDatURLs("https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/geosite-lite.dat"); len(chain) < 2 {
		t.Fatalf("ResolveGeoSiteDatURLs = %v", chain)
	}
}

func TestStreamingUpdaterETagProbeAndFallback(t *testing.T) {
	if sz, ok := ParseJSDelivrETagSize(`W/"1a2b-deadbeef"`); !ok || sz != 0x1a2b {
		t.Fatalf("ParseJSDelivrETagSize = (%d, %v)", sz, ok)
	}
	dat := buildTestGeoIPDat(map[string][]netip.Prefix{
		"CN": {netip.MustParsePrefix("114.114.114.0/24")},
	})
	site := buildTestGeoSiteDat(map[string][]testSiteDomain{
		"cn": {{kind: DomainTypeRootDomain, value: "example.cn"}},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("ETag", `W/"100-abc"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		switch r.URL.Path {
		case "/geoip.dat":
			_, _ = w.Write(dat)
		case "/geosite.dat":
			_, _ = w.Write(site)
		default:
			http.Error(w, "nope", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sz, src, err := ProbeURLSize(context.Background(), srv.Client(), srv.URL+"/geoip.dat")
	if err != nil || sz != 0x100 || src != "etag-hex" {
		t.Fatalf("ProbeURLSize = (%d, %q, %v)", sz, src, err)
	}

	u := NewUpdater(srv.Client())
	geoPath := filepath.Join(t.TempDir(), "geoip.dat")
	res, err := u.UpdateGeoIPFile(context.Background(), geoPath, 0, []string{srv.URL + "/geoip.dat"}, false)
	if err != nil || res.SizeBytes != int64(len(dat)) {
		t.Fatalf("UpdateGeoIPFile = (%+v, %v)", res, err)
	}
	sitePath := filepath.Join(t.TempDir(), "geosite.dat")
	sres, err := u.UpdateGeoSiteFile(context.Background(), sitePath, 0, []string{srv.URL + "/geosite.dat"}, false)
	if err != nil || sres.SizeBytes != int64(len(site)) {
		t.Fatalf("UpdateGeoSiteFile = (%+v, %v)", sres, err)
	}
	sdb, err := LoadSiteFile(sitePath, "cn")
	if err != nil || !sdb.Match("www.example.cn", "cn") {
		t.Fatalf("LoadSiteFile after update failed: %v", err)
	}
}

func TestDBIPASNLitePresetURLs(t *testing.T) {
	if !IsSupportedGeoIPSource(SourceDBIPASNLite) {
		t.Fatalf("expected %q to be a supported GeoIP source", SourceDBIPASNLite)
	}
	urls := PresetURLs(SourceDBIPASNLite, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC))
	if len(urls) != 2 {
		t.Fatalf("PresetURLs(%q) len = %d, want 2: %v", SourceDBIPASNLite, len(urls), urls)
	}
	if urls[0] != "https://download.db-ip.com/free/dbip-asn-lite-2026-12.mmdb.gz" ||
		urls[1] != "https://download.db-ip.com/free/dbip-asn-lite-2026-11.mmdb.gz" {
		t.Fatalf("unexpected DB-IP ASN Lite URLs: %v", urls)
	}
}

func TestDBIPPreviousMonthAtMonthEnd(t *testing.T) {
	for _, tc := range []struct{ day, current, previous string }{
		{"2026-03-31T23:00:00Z", "2026-03", "2026-02"},
		{"2024-03-30T00:00:00Z", "2024-03", "2024-02"},
		{"2027-02-01T02:00:00+08:00", "2027-01", "2026-12"},
	} {
		at, err := time.Parse(time.RFC3339, tc.day)
		if err != nil {
			t.Fatal(err)
		}
		for _, source := range []string{SourceDBIPCityLite, SourceDBIPASNLite} {
			urls := PresetURLs(source, at)
			base := "https://download.db-ip.com/free/" + source + "-"
			if len(urls) != 2 || urls[0] != base+tc.current+".mmdb.gz" || urls[1] != base+tc.previous+".mmdb.gz" {
				t.Errorf("%s on %s: %v", source, tc.day, urls)
			}
		}
	}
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
