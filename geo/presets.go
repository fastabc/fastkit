package geo

import (
	"slices"
	"strings"
	"time"
)

// Edition identifiers for GeoIP.dat / GeoSite.dat mirror chain resolution.
const (
	EditionCustom       = "custom"
	EditionFull         = "full"
	EditionLite         = "lite"
	EditionLoyalsoldier = "loyalsoldier"
)

// Supported scheduled database update sources.
const (
	// City-level MMDB sources.
	SourceDBIPCityLite = "dbip-city-lite"
	SourceMaxMindCity  = "maxmind-city"
	SourceP3TERXCity   = "p3terx-city"

	// Country-level MMDB sources.
	SourceMaxMindCountry           = "maxmind-country"
	SourceP3TERXCountry            = "p3terx-country"
	SourceMetaCubeXCountryMMDB     = "metacubex-country-mmdb"
	SourceMetaCubeXCountryLiteMMDB = "metacubex-country-lite-mmdb"
	SourceLoyalsoldierMMDB         = "loyalsoldier-mmdb"

	// ASN MMDB sources.
	SourceDBIPASNLite      = "dbip-asn-lite"
	SourceMaxMindASN       = "maxmind-asn"
	SourceP3TERXASN        = "p3terx-asn"
	SourceMetaCubeXASNMMDB = "metacubex-asn-mmdb"

	// V2Ray / Mihomo GeoIP.dat sources.
	SourceMetaCubeXLite         = "metacubex-lite"
	SourceMetaCubeXFull         = "metacubex-full"
	SourceLoyalsoldier          = "loyalsoldier"
	SourceLoyalsoldierCNPrivate = "loyalsoldier-cn-private"

	// V2Ray / Mihomo GeoSite.dat sources (for Updater.UpdateGeoSiteFile; rejected by GeoIP Provider).
	SourceMetaCubeXSiteLite = "metacubex-geosite-lite"
	SourceMetaCubeXSiteFull = "metacubex-geosite-full"
	SourceLoyalsoldierSite  = "loyalsoldier-geosite"

	// Custom ordered mirror chain via UpdateConfig.URLs.
	SourceURL = "url"
)

// Ordered mirror chains for popular open-source GeoIP and GeoSite databases
// (CDN first, GitHub Release direct fallback last).
var (
	DefaultMetaCubeXGeoIPLiteURLs = []string{
		"https://testingcf.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/geoip-lite.dat",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/geoip-lite.dat",
		"https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/geoip-lite.dat",
	}
	DefaultMetaCubeXGeoIPFullURLs = []string{
		"https://testingcf.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/geoip.dat",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/geoip.dat",
		"https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/geoip.dat",
	}
	DefaultLoyalsoldierGeoIPURLs = []string{
		"https://testingcf.jsdelivr.net/gh/Loyalsoldier/v2ray-rules-dat@release/geoip.dat",
		"https://cdn.jsdelivr.net/gh/Loyalsoldier/v2ray-rules-dat@release/geoip.dat",
		"https://github.com/Loyalsoldier/v2ray-rules-dat/releases/download/latest/geoip.dat",
	}
	DefaultLoyalsoldierCNPrivateURLs = []string{
		"https://testingcf.jsdelivr.net/gh/Loyalsoldier/geoip@release/geoip-only-cn-private.dat",
		"https://cdn.jsdelivr.net/gh/Loyalsoldier/geoip@release/geoip-only-cn-private.dat",
		"https://github.com/Loyalsoldier/geoip/releases/latest/download/geoip-only-cn-private.dat",
	}
	DefaultMetaCubeXGeoSiteLiteURLs = []string{
		"https://testingcf.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/geosite-lite.dat",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/geosite-lite.dat",
		"https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/geosite-lite.dat",
	}
	DefaultMetaCubeXGeoSiteFullURLs = []string{
		"https://testingcf.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/geosite.dat",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/geosite.dat",
		"https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/geosite.dat",
	}
	DefaultLoyalsoldierGeoSiteURLs = []string{
		"https://testingcf.jsdelivr.net/gh/Loyalsoldier/v2ray-rules-dat@release/geosite.dat",
		"https://cdn.jsdelivr.net/gh/Loyalsoldier/v2ray-rules-dat@release/geosite.dat",
		"https://github.com/Loyalsoldier/v2ray-rules-dat/releases/download/latest/geosite.dat",
	}
	DefaultMetaCubeXCountryMMDBURLs = []string{
		"https://testingcf.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/country.mmdb",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/country.mmdb",
		"https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/country.mmdb",
	}
	DefaultMetaCubeXCountryLiteMMDBURLs = []string{
		"https://testingcf.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/country-lite.mmdb",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/country-lite.mmdb",
		"https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/country-lite.mmdb",
	}
	DefaultMetaCubeXASNMMDBURLs = []string{
		"https://testingcf.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/GeoLite2-ASN.mmdb",
		"https://cdn.jsdelivr.net/gh/MetaCubeX/meta-rules-dat@release/GeoLite2-ASN.mmdb",
		"https://github.com/MetaCubeX/meta-rules-dat/releases/download/latest/GeoLite2-ASN.mmdb",
	}
	DefaultLoyalsoldierCountryMMDBURLs = []string{
		"https://testingcf.jsdelivr.net/gh/Loyalsoldier/geoip@release/Country.mmdb",
		"https://cdn.jsdelivr.net/gh/Loyalsoldier/geoip@release/Country.mmdb",
		"https://github.com/Loyalsoldier/geoip/releases/latest/download/Country.mmdb",
	}
	DefaultP3TERXCityURLs = []string{
		"https://github.com/P3TERX/GeoLite.mmdb/releases/latest/download/GeoLite2-City.mmdb",
	}
	DefaultP3TERXCountryURLs = []string{
		"https://github.com/P3TERX/GeoLite.mmdb/releases/latest/download/GeoLite2-Country.mmdb",
	}
	DefaultP3TERXASNURLs = []string{
		"https://github.com/P3TERX/GeoLite.mmdb/releases/latest/download/GeoLite2-ASN.mmdb",
	}
)

var geoIPSources = []string{
	SourceDBIPCityLite,
	SourceMaxMindCity,
	SourceP3TERXCity,
	SourceMaxMindCountry,
	SourceP3TERXCountry,
	SourceMetaCubeXCountryMMDB,
	SourceMetaCubeXCountryLiteMMDB,
	SourceLoyalsoldierMMDB,
	SourceDBIPASNLite,
	SourceMaxMindASN,
	SourceP3TERXASN,
	SourceMetaCubeXASNMMDB,
	SourceMetaCubeXLite,
	SourceMetaCubeXFull,
	SourceLoyalsoldier,
	SourceLoyalsoldierCNPrivate,
	SourceURL,
}

var allSources = append(append([]string(nil), geoIPSources...),
	SourceMetaCubeXSiteLite,
	SourceMetaCubeXSiteFull,
	SourceLoyalsoldierSite,
)

// SupportedSources returns all recognized GeoIP and GeoSite preset names.
func SupportedSources() []string {
	return append([]string(nil), allSources...)
}

// IsSupportedSource reports whether source matches any GeoIP or GeoSite preset.
func IsSupportedSource(source string) bool {
	s := strings.ToLower(strings.TrimSpace(source))
	for _, candidate := range allSources {
		if candidate == s {
			return true
		}
	}
	return false
}

// IsSupportedGeoIPSource reports whether source is valid for a GeoIP Provider.
func IsSupportedGeoIPSource(source string) bool {
	s := strings.ToLower(strings.TrimSpace(source))
	for _, candidate := range geoIPSources {
		if candidate == s {
			return true
		}
	}
	return false
}

// PresetURLs returns a defensive copy of the ordered mirror chain for source.
func PresetURLs(source string, now time.Time) []string {
	if now.IsZero() {
		now = time.Now()
	}
	source = strings.ToLower(strings.TrimSpace(source))
	switch source {
	case SourceDBIPCityLite, SourceDBIPASNLite:
		// Subtract from the first of the month. March 31 minus one month
		// otherwise normalizes back into March.
		year, month, _ := now.UTC().Date()
		current := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
		base := "https://download.db-ip.com/free/" + source + "-"
		return []string{
			base + current.Format("2006-01") + ".mmdb.gz",
			base + current.AddDate(0, -1, 0).Format("2006-01") + ".mmdb.gz",
		}
	case SourceMaxMindCity:
		return []string{"https://download.maxmind.com/geoip/databases/GeoLite2-City/download?suffix=tar.gz"}
	case SourceMaxMindCountry:
		return []string{"https://download.maxmind.com/geoip/databases/GeoLite2-Country/download?suffix=tar.gz"}
	case SourceMaxMindASN:
		return []string{"https://download.maxmind.com/geoip/databases/GeoLite2-ASN/download?suffix=tar.gz"}
	case SourceP3TERXCity:
		return append([]string(nil), DefaultP3TERXCityURLs...)
	case SourceP3TERXCountry:
		return append([]string(nil), DefaultP3TERXCountryURLs...)
	case SourceP3TERXASN:
		return append([]string(nil), DefaultP3TERXASNURLs...)
	case SourceMetaCubeXCountryMMDB:
		return append([]string(nil), DefaultMetaCubeXCountryMMDBURLs...)
	case SourceMetaCubeXCountryLiteMMDB:
		return append([]string(nil), DefaultMetaCubeXCountryLiteMMDBURLs...)
	case SourceMetaCubeXASNMMDB:
		return append([]string(nil), DefaultMetaCubeXASNMMDBURLs...)
	case SourceLoyalsoldierMMDB:
		return append([]string(nil), DefaultLoyalsoldierCountryMMDBURLs...)
	case SourceMetaCubeXLite:
		return append([]string(nil), DefaultMetaCubeXGeoIPLiteURLs...)
	case SourceMetaCubeXFull:
		return append([]string(nil), DefaultMetaCubeXGeoIPFullURLs...)
	case SourceLoyalsoldier:
		return append([]string(nil), DefaultLoyalsoldierGeoIPURLs...)
	case SourceLoyalsoldierCNPrivate:
		return append([]string(nil), DefaultLoyalsoldierCNPrivateURLs...)
	case SourceMetaCubeXSiteLite:
		return append([]string(nil), DefaultMetaCubeXGeoSiteLiteURLs...)
	case SourceMetaCubeXSiteFull:
		return append([]string(nil), DefaultMetaCubeXGeoSiteFullURLs...)
	case SourceLoyalsoldierSite:
		return append([]string(nil), DefaultLoyalsoldierGeoSiteURLs...)
	default:
		return nil
	}
}

// DetectDatEdition infers "lite", "full", "loyalsoldier", or "custom" from a
// configured GeoIP.dat / GeoSite.dat URL. Empty URL defaults to EditionLite.
func DetectDatEdition(configuredURL string) string {
	raw := strings.TrimSpace(configuredURL)
	if raw == "" {
		return EditionLite
	}
	switch {
	case slices.Contains(DefaultLoyalsoldierGeoIPURLs, raw), slices.Contains(DefaultLoyalsoldierGeoSiteURLs, raw):
		return EditionLoyalsoldier
	case slices.Contains(DefaultMetaCubeXGeoIPLiteURLs, raw), slices.Contains(DefaultMetaCubeXGeoSiteLiteURLs, raw):
		return EditionLite
	case slices.Contains(DefaultMetaCubeXGeoIPFullURLs, raw), slices.Contains(DefaultMetaCubeXGeoSiteFullURLs, raw):
		return EditionFull
	default:
		return EditionCustom
	}
}

// PresetGeoIPDatURLs returns ordered same-edition GeoIP.dat download mirrors.
func PresetGeoIPDatURLs(edition, customURL string) []string {
	return presetDatURLs(edition, customURL, DefaultMetaCubeXGeoIPLiteURLs, DefaultMetaCubeXGeoIPFullURLs, DefaultLoyalsoldierGeoIPURLs)
}

// PresetGeoSiteDatURLs returns ordered same-edition GeoSite.dat download mirrors.
func PresetGeoSiteDatURLs(edition, customURL string) []string {
	return presetDatURLs(edition, customURL, DefaultMetaCubeXGeoSiteLiteURLs, DefaultMetaCubeXGeoSiteFullURLs, DefaultLoyalsoldierGeoSiteURLs)
}

func presetDatURLs(edition, customURL string, lite, full, loyal []string) []string {
	switch strings.ToLower(strings.TrimSpace(edition)) {
	case EditionFull:
		return append([]string(nil), full...)
	case EditionLoyalsoldier:
		return append([]string(nil), loyal...)
	case EditionCustom:
		if u := strings.TrimSpace(customURL); u != "" {
			return []string{u}
		}
		return nil
	default:
		return append([]string(nil), lite...)
	}
}

// ResolveGeoIPDatURLs builds a fallback chain matched to configuredURL's edition.
func ResolveGeoIPDatURLs(configuredURL string) []string {
	return resolveDatMirrorChain(configuredURL, DefaultMetaCubeXGeoIPLiteURLs, DefaultMetaCubeXGeoIPFullURLs, DefaultLoyalsoldierGeoIPURLs)
}

// ResolveGeoSiteDatURLs builds a fallback chain matched to configuredURL's edition.
func ResolveGeoSiteDatURLs(configuredURL string) []string {
	return resolveDatMirrorChain(configuredURL, DefaultMetaCubeXGeoSiteLiteURLs, DefaultMetaCubeXGeoSiteFullURLs, DefaultLoyalsoldierGeoSiteURLs)
}

func resolveDatMirrorChain(configuredURL string, liteMirrors, fullMirrors, loyalMirrors []string) []string {
	raw := strings.TrimSpace(configuredURL)
	if raw == "" {
		return append([]string(nil), liteMirrors...)
	}
	// Custom, signed and revision-pinned sources must not silently switch
	// publishers or versions just because their basename is geoip.dat.
	for _, mirrors := range [][]string{liteMirrors, fullMirrors, loyalMirrors} {
		if slices.Contains(mirrors, raw) {
			return appendUniqueURLs(raw, mirrors)
		}
	}
	return []string{raw}
}

func appendUniqueURLs(primary string, mirrors []string) []string {
	out := make([]string, 0, 1+len(mirrors))
	seen := make(map[string]struct{}, 1+len(mirrors))
	if primary != "" {
		out = append(out, primary)
		seen[primary] = struct{}{}
	}
	for _, m := range mirrors {
		if m == "" {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	return out
}
