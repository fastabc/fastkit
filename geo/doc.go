// Package geo provides immutable, unified IP geolocation, ASN, and domain
// category lookup backed by MaxMind MMDB v2 (.mmdb), V2Ray/Mihomo GeoIP.dat
// (.dat), and V2Ray/Mihomo GeoSite.dat (.dat), together with a shared
// Seek-skipping streaming reader, startup prefix cache, lock-free
// atomic.Pointer hot reloading, and a low-memory streaming updater.
//
// Databases are never memory-mapped (no mmap), so external atomic replacements
// or accidental in-place writes cannot trigger SIGBUS crashes in active readers.
// GeoIP.dat uses bart routing tables for membership and country lookup.
// LoadGeoIPPrefixes reads coalesced CIDRs without constructing lookup tables.
// GeoSite.dat reuses domainmatch.ACMatcher and string arenas for compact
// immutable domain classification.
package geo
