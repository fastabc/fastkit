# `github.com/fastabc/fastkit/geo`

[中文文档](README.zh.md) · [FastKit](../README.md)

Optional Go `1.26.0+` submodule unifying immutable IP geolocation/ASN (**MaxMind MMDB v2** + **V2Ray/Mihomo `GeoIP.dat`**) and domain category (**V2Ray/Mihomo `GeoSite.dat`**) lookup, shared `Seek`-skipping streaming readers, a 30s startup prefix cache, lock-free `atomic.Pointer` hot reloading, and an SSRF-safe low-memory streaming updater.

## Design Guarantees

- **Zero `mmap` / SIGBUS-safe**: databases are parsed into immutable in-memory structures (`[]byte` for MMDB v2, `bart.Table` for `GeoIP.dat`, string arenas + `domainmatch.ACMatcher` + combined regexes for `GeoSite.dat`). Atomic replacements—or even accidental in-place writes—cannot trigger `SIGBUS`.
- **Dual format & dual memory/lookup profiles**:
  - **Full-DB global lookup** (`.mmdb`): pure-Go MMDB v2 reader supporting 24/28/32-bit trees, IPv4 & IPv6, pointer compression, standard nested City/Country/Subdivisions/ASN schemas, and flat City/ASN fields.
  - **Low-memory selective extraction** (`GeoIP.dat` & `GeoSite.dat`): shared `Seek`-skipping streaming reader skips unwanted tags when `WithWantedCodes` / `wantedTags` are passed, indexing only needed tags (`bart.Table` at `0 allocs/op` for `LookupCountry`/`MatchCode`, direct `Prefixes()` enumeration, and `SiteDB` with `ForEachDomain`/`ForEachEntry` avoiding intermediate slices; `CategoryMeta` and `Entry` return independent regex objects).
  - **Startup prefix cache**: `CNPrefixes`, `CountryPrefixes`, and `ClearPrefixCache` share coalesced (`netx.CoalescePrefixes`) CIDRs for 30 seconds across startup consumers to avoid duplicate file scans.
- **Minimal isolated dependencies**: depends only on `github.com/fastabc/fastkit` and zero-transitive-dep `github.com/gaissmai/bart`. The FastKit root module stays strictly Go `1.25.0` zero-dependency.
- **Fail-closed updates & LKG retention**: default HTTP client uses `netx/ssrf` (max 5 validated redirects); license key files are read via `fsx.ReadProtectedFile`. Supports `ETag` / `If-Modified-Since` conditional GET (`304 Not Modified`), `ProbeURLSize` (HEAD / jsDelivr weak ETag hex length), O(1)-heap streaming `.dat` validation and atomic replacement, optional `FallbackToLite`, and raw / `.gz` / `.tar.gz` extraction bounded by `MaxBytes`.

For a client address, `geo.LookupPublicRemote(raw, city, asn)` accepts one public IP or numeric IP:port, not proxy header lists. It returns location, ASN, and whether either matched. An absent ASN source falls back to the city database; an independently configured ASN source that misses does not. During conditional refresh, the validator, installed file, and active snapshot must agree. A normal 304 leaves the reload timestamp unchanged; reactivating a restored file advances it.

## Installation

```bash
go get github.com/fastabc/fastkit/geo@v0.5.0
```

## Quick Start

### 1. Direct Read (MMDB City, Low-RAM `GeoIP.dat`, and `GeoSite.dat`)

```go
// Full MMDB City lookup (no mmap)
db, err := geo.OpenFile("/var/lib/geo/GeoLite2-City.mmdb")
if err != nil {
    return err
}
loc := db.LookupLocation(netip.MustParseAddr("8.8.8.8"))

// Low-memory GeoIP.dat: skip everything except CN and PRIVATE via Seek
ipDB, err := geo.LoadGeoIPFile("/var/lib/geo/geoip.dat", "CN", "PRIVATE")
if err != nil {
    return err
}
isCN := ipDB.MatchCode(netip.MustParseAddr("114.114.114.114"), "CN")
cnCIDRs := ipDB.Prefixes("CN")

// For a routing table, load coalesced CIDRs in one pass.
groups, err := geo.LoadGeoIPPrefixes("/var/lib/geo/geoip.dat", "cn", "jp")
if err != nil {
    return err
}
jpCIDRs := groups["JP"]

// Shared 30s startup cache (call ClearPrefixCache once modules finish loading)
cn, err := geo.CNPrefixes("/var/lib/geo/geoip.dat")
if err != nil {
    return err
}
defer geo.ClearPrefixCache()

// Low-memory GeoSite.dat: skip unwanted categories via Seek
siteDB, err := geo.LoadSiteFile("/var/lib/geo/geosite.dat", "cn", "openai")
if err != nil {
    return err
}
hit := siteDB.Match("www.example.cn", "cn")
```

`LoadGeoIPPrefixes` returns a caller-owned map and slices. It merges overlapping and adjacent CIDRs per code without building lookup tables or filling the startup cache. Omitting the codes loads all groups. Missing codes are absent. Use `DB.Prefixes` to enumerate the individual prefixes stored in a lookup table. `CountryPrefixes` caches one coalesced group and returns a defensive copy.

For a host that needs only repeated GeoIP.dat membership tests, use
`geo.OpenFile(path, geo.WithFormat(geo.FormatGeoIPDat), geo.WithWantedCodes("CN", "JP"), geo.WithMembershipOnly())`.
This skips the additional cross-country index; `MatchCode`, `Codes` and
`Prefixes` keep their usual meaning, while `LookupCountry` and `LookupLocation`
return empty results. The option does not affect MMDB or default country lookups.
For hosts that only consume CIDR lists, prefer `LoadGeoIPPrefixes` instead.

Both file streaming callbacks receive uppercase tags. `SiteDB.Categories` returns lowercase tags. Normalize keys when joining these results. `StreamGeoSiteFile` trims ASCII whitespace and preserves case in each value. Copy the byte slice before retaining it. The file reader can skip a group larger than 64 MiB when its leading tag identifies it as unwanted. Materialized groups still have a 64 MiB limit.

MMDB file loads allocate a single descriptor-sized snapshot; a truncated or grown file is rejected. Numeric metadata is range checked. GeoSite keeps regex syntax intact while matching normalized hostnames; returned regex objects cannot mutate a published snapshot. `ParseClientIP` and `IsNonPublicAddr` are geolocation helpers, not trusted-proxy or network authorization checks.

The standalone updater checks nested CIDR or domain records before replacing a file. A missing protobuf mask represents a default route only for an all-zero IPv4 or IPv6 address. A mapped IPv4 prefix requires at least 96 bits. Unsupported domain types and malformed protobuf records return errors. For compatibility with GeoSite sources, the matcher skips individual expressions unsupported by Go RE2 rather than discarding an entire category; streaming callers receive their original regex text. The downloader validates record encoding and type, not RE2 compilation. The positive CIDR APIs reject a selected GeoIP group with `reverse_match` (`ErrUnsupportedFormat`); selective readers can skip unwanted groups, while the updater validates the entire downloaded database before replacement.

### 2. Mode A: External File Hot-Reload (Ops-Managed `geoipupdate` / Timer)

```go
p, err := geo.NewProvider(geo.ProviderConfig{
    Path:           "/var/lib/geo/GeoLite2-City.mmdb",
    ReloadInterval: 5 * time.Minute,
})
if err != nil {
    return err
}
defer p.Close()

go p.Run(ctx) // polls (modTime, size, inode) and swaps atomic.Pointer safely
```

Cache and Provider snapshots bind metadata to the opened file identity, including on Windows; replacing the file with a different same-size/same-mtime file invalidates the snapshot. A provider's `Close` stops its background `Run` and cancels in-flight updates. Existing immutable snapshots remain usable for lookups; an injected HTTP client remains caller-owned.

### 3. Mode B: Built-In Scheduled Updater (Server or Low-RAM Host)

```go
// Managed Provider auto-update (DB-IP City Lite, MaxMind, P3TERX, MetaCubeX, Loyalsoldier, or custom URL)
p, err := geo.NewProvider(geo.ProviderConfig{
    Path:                "/var/lib/geo/dbip-city-lite.mmdb",
    AllowMissingInitial: true,
    ReloadInterval:      5 * time.Minute,
    Update: &geo.UpdateConfig{
        Source:   geo.SourceDBIPCityLite,
        Interval: 7 * 24 * time.Hour,
    },
})
if err != nil {
    return err
}
defer p.Close()
go p.Run(ctx)

// Standalone O(1)-heap streaming updater for GeoIP.dat / GeoSite.dat
// Pass a custom *http.Client (e.g. ssrf.NewHTTPClient with DialControl) if needed.
u := geo.NewUpdater(nil)
_, _ = u.UpdateGeoIPFile(ctx, "/var/lib/geo/geoip.dat", 64<<20, geo.DefaultMetaCubeXGeoIPFullURLs, true)
_, _ = u.UpdateGeoSiteFile(ctx, "/var/lib/geo/geosite.dat", 64<<20, geo.DefaultMetaCubeXGeoSiteFullURLs, true)
```

Provider operations waiting for another update or reload respect caller cancellation; they need not wait for the operation holding the gate to finish.

A conditional response (304) is accepted only for a matching installed file: it advances `LastUpdate`, not `LastReload`. Every mirror, including Lite fallback, respects `MaxBytes` and provider `MaxFileBytes`; tar.gz limits apply to the entire decompressed stream with gzip integrity checked before replacement.

## Curated Data Sources

All presets are exported from [`presets.go`](presets.go) (`Source*`, `Default*URLs`, `SupportedSources()`, `IsSupportedSource()`, `IsSupportedGeoIPSource()`, `PresetURLs()`, `DetectDatEdition()`, `ResolveGeoIPDatURLs()`, `ResolveGeoSiteDatURLs()`).

### City-Level MMDB (Country / Region / City)

| Preset | Format | Source / Repository | Auth & License | Notes |
| --- | --- | --- | --- | --- |
| `dbip-city-lite` (`SourceDBIPCityLite`) | `.mmdb.gz` | [DB-IP City Lite](https://db-ip.com/db/download/ip-to-city-lite) | **Keyless** · CC BY 4.0 (attribution required) | Monthly (`YYYY-MM`); falls back to previous month on 404 |
| `maxmind-city` (`SourceMaxMindCity`) | `.tar.gz` | [MaxMind GeoLite2-City](https://dev.maxmind.com/geoip/geolite2-free-geolocation-data) | Free Account ID + License Key · GeoLite2 EULA | Twice weekly; best production accuracy |
| `p3terx-city` (`SourceP3TERXCity`) | `.mmdb` | [`P3TERX/GeoLite.mmdb`](https://github.com/P3TERX/GeoLite.mmdb) | Keyless community mirror | ~Every 3 days (`GeoLite2-City.mmdb`, ~48 MB) |

### Country-Level & ASN MMDB

| Preset | Format | Source / Repository | Auth & License | Notes |
| --- | --- | --- | --- | --- |
| `dbip-asn-lite` (`SourceDBIPASNLite`) | `.mmdb.gz` | [DB-IP ASN Lite](https://db-ip.com/db/download/ip-to-asn-lite) | **Keyless** · CC BY 4.0 (attribution required) | Monthly (`YYYY-MM`); falls back to previous month on 404 |
| `maxmind-country` / `maxmind-asn` | `.tar.gz` | [MaxMind GeoLite2](https://dev.maxmind.com/geoip/geolite2-free-geolocation-data) | Free Account ID + License Key · GeoLite2 EULA | Official Country / ASN MMDB |
| `metacubex-country-mmdb` / `metacubex-country-lite-mmdb` | `.mmdb` | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | Keyless · CDN mirror chain | `country.mmdb` (~7 MB) / `country-lite.mmdb` (~0.4 MB) |
| `metacubex-asn-mmdb` | `.mmdb` | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | Keyless · CDN mirror chain | `GeoLite2-ASN.mmdb` (~8.7 MB) |
| `loyalsoldier-mmdb` | `.mmdb` | [`Loyalsoldier/geoip`](https://github.com/Loyalsoldier/geoip) | Keyless · CDN mirror chain | `Country.mmdb` (~7 MB); `Country-only-cn-private.mmdb` via `url` |
| `p3terx-country` / `p3terx-asn` | `.mmdb` | [`P3TERX/GeoLite.mmdb`](https://github.com/P3TERX/GeoLite.mmdb) | Keyless community mirror | `GeoLite2-Country.mmdb` (~3.3 MB) / `GeoLite2-ASN.mmdb` (~8.7 MB) |
| Custom `url` | `.mmdb` | [`Dreamacro/maxmind-geoip`](https://github.com/Dreamacro/maxmind-geoip) | Keyless | `Country.mmdb` (~3.2 MB) |
| Reference only (Git LFS) | `.mmdb` | [`iplocate/ip-address-databases`](https://github.com/iplocate/ip-address-databases) | CC BY-SA 4.0 (attribution required) | Country & ASN only (no City); Git LFS pointers |

### V2Ray / Mihomo `GeoIP.dat` & `GeoSite.dat`

| Preset | Asset | Repository | Notes |
| --- | --- | --- | --- |
| `metacubex-lite` (`SourceMetaCubeXLite`) | `geoip-lite.dat` (~0.2 MB) | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | Smallest footprint; default fallback for `FallbackToLite` |
| `metacubex-full` (`SourceMetaCubeXFull`) | `geoip.dat` (~16 MB) | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | Full countries & named categories |
| `loyalsoldier` (`SourceLoyalsoldier`) | `geoip.dat` (~16 MB) | [`Loyalsoldier/v2ray-rules-dat`](https://github.com/Loyalsoldier/v2ray-rules-dat) | Popular community full edition |
| `loyalsoldier-cn-private` | `geoip-only-cn-private.dat` (~0.3 MB) | [`Loyalsoldier/geoip`](https://github.com/Loyalsoldier/geoip) | Minimal `CN` + `PRIVATE` subset |
| `metacubex-geosite-lite` (`SourceMetaCubeXSiteLite`) | `geosite-lite.dat` | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | Compact domain categories; default `GeoSite` fallback |
| `metacubex-geosite-full` (`SourceMetaCubeXSiteFull`) | `geosite.dat` | [`MetaCubeX/meta-rules-dat`](https://github.com/MetaCubeX/meta-rules-dat) | Full domain categories |
| `loyalsoldier-geosite` (`SourceLoyalsoldierSite`) | `geosite.dat` | [`Loyalsoldier/v2ray-rules-dat`](https://github.com/Loyalsoldier/v2ray-rules-dat) | Community full `GeoSite.dat` |

Registered GitHub-hosted presets try mirrors in order: `https://testingcf.jsdelivr.net/gh/...` → `https://cdn.jsdelivr.net/gh/...` → GitHub Release direct URL fallback. A custom or revision-pinned URL is not silently switched to another publisher or revision. Built-in logs and errors omit credential-bearing paths and queries; callers should not log the full `UpdateResult.UsedURL`. Wrapped causes remain inspectable with `errors.Is` and `errors.As`; do not log an explicitly unwrapped transport error, which may contain the original signed URL. Note that `sapics/ip-location-db` splits City MMDB into separate IPv4/IPv6 files with flat fields; unified dual-stack City sources (`dbip-city-lite`, `maxmind-city`, `p3terx-city`) are recommended.
