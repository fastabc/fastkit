package consumer

import (
	"context"
	"net/netip"
	"path/filepath"
	"testing"

	"github.com/fastabc/fastkit/geo"
)

func TestOptionalGeoSubmoduleConsumer(t *testing.T) {
	if _, err := geo.OpenBytes(nil); err == nil {
		t.Fatal("expected error for empty payload")
	}
	if addr, ok := geo.ParseClientIP("203.0.113.10:443"); !ok || !geo.IsNonPublicAddr(addr) {
		t.Fatalf("ParseClientIP/IsNonPublicAddr = (%v, %v)", addr, ok)
	}
	if !geo.IsSupportedGeoIPSource(geo.SourceDBIPCityLite) || geo.IsSupportedGeoIPSource(geo.SourceMetaCubeXSiteLite) {
		t.Fatal("unexpected IsSupportedGeoIPSource classification")
	}
	// Minimal independent DAT fixtures: one public CIDR and one suffix.
	ipBytes := []byte{
		0x0a, 0x0e, 0x0a, 2, 'C', 'N',
		0x12, 8, 0x0a, 4, 8, 8, 8, 0, 0x10, 24,
	}
	ip, err := geo.ParseGeoIP(ipBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !ip.MatchCode(netip.MustParseAddr("8.8.8.42"), "cn") || ip.MatchCode(netip.MustParseAddr("198.51.100.8"), "CN") {
		t.Fatal("published geo: CIDR match or miss is wrong")
	}
	if loc, _, ok := geo.LookupPublicRemote("8.8.8.42:443", ip, nil); !ok || loc.CountryCode != "CN" {
		t.Fatalf("public remote: %+v, found=%v", loc, ok)
	}
	if _, _, ok := geo.LookupPublicRemote("192.0.2.42", ip, nil); ok {
		t.Fatal("documentation IP must not be enriched")
	}
	membership, err := geo.OpenBytes(ipBytes, geo.WithMembershipOnly())
	if err != nil || !membership.MatchCode(netip.MustParseAddr("8.8.8.42"), "CN") ||
		membership.LookupCountry(netip.MustParseAddr("8.8.8.42")) != "" {
		t.Fatalf("published geo: membership-only contract failed (%v)", err)
	}
	site, err := geo.ParseSite(append([]byte{
		0x0a, 0x16, 0x0a, 2, 'C', 'N', 0x12, 0x10, 0x08, 2, 0x12, 12,
	}, "example.test"...))
	if err != nil {
		t.Fatal(err)
	}
	if !site.Match("www.example.test", "cn") || site.Match("notexample.test", "cn") {
		t.Fatal("published geo: suffix match or boundary is wrong")
	}
	if u := geo.NewUpdater(nil); u == nil {
		t.Fatal("expected non-nil Updater")
	}
	p, err := geo.NewProvider(geo.ProviderConfig{
		Path:                filepath.Join(t.TempDir(), "missing.mmdb"),
		AllowMissingInitial: true,
		DisableWatch:        true,
	})
	if err != nil {
		t.Fatalf("geo.NewProvider: %v", err)
	}
	defer p.Close()
	if got := p.LookupLocation(netip.MustParseAddr("8.8.8.8")); !got.IsZero() {
		t.Fatalf("expected empty location, got %+v", got)
	}
	if reloaded, err := p.Reload(context.Background()); err == nil || reloaded {
		t.Fatalf("expected stat error for missing file, got (%v, %v)", reloaded, err)
	}
}
