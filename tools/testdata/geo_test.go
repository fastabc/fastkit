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
	if _, err := geo.ParseSite([]byte{0x0a, 0x04, 0x0a, 0x02, 'c', 'n'}); err != nil {
		t.Fatalf("geo.ParseSite: %v", err)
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
