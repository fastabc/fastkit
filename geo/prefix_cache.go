package geo

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fastabc/fastkit/netx"
)

const prefixCacheTTL = 30 * time.Second

type prefixCacheEntry struct {
	expiresAt time.Time
	stamp     fileStamp
	prefixes  []netip.Prefix
}

func (e prefixCacheEntry) matches(stamp fileStamp, now time.Time) bool {
	return now.Before(e.expiresAt) && e.stamp.matches(stamp)
}

var prefixCache = struct {
	mu      sync.RWMutex
	entries map[string]prefixCacheEntry
}{
	entries: make(map[string]prefixCacheEntry),
}

// ClearPrefixCache releases cached CIDR slices once startup consumers have
// loaded them into their runtime routing tables, avoiding duplicate residency.
func ClearPrefixCache() {
	prefixCache.mu.Lock()
	clear(prefixCache.entries)
	prefixCache.mu.Unlock()
}

// CNPrefixes streams the "CN" CIDR prefixes from GeoIP.dat at path, coalesced
// via netx.CoalescePrefixes and cached briefly (30s TTL) across startup callers.
func CNPrefixes(path string) ([]netip.Prefix, error) {
	return CountryPrefixes(path, "CN")
}

// CountryPrefixes streams CIDR prefixes for countryCode (case-insensitive) from
// GeoIP.dat at path, coalesced via netx.CoalescePrefixes and cached briefly
// (30s TTL) across startup consumers.
func CountryPrefixes(path, countryCode string) ([]netip.Prefix, error) {
	code := strings.ToUpper(strings.TrimSpace(countryCode))
	if code == "" {
		code = "CN"
	}
	cleanPath := strings.TrimSpace(path)
	if cleanPath != "" {
		cleanPath = filepath.Clean(cleanPath)
	}
	cacheKey := cleanPath + "\x00" + code

	stamp, err := statFileStamp(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("geo: stat %s: %w", path, err)
	}
	now := time.Now()

	prefixCache.mu.RLock()
	if entry, ok := prefixCache.entries[cacheKey]; ok && entry.matches(stamp, now) {
		prefixCache.mu.RUnlock()
		return slices.Clone(entry.prefixes), nil
	}
	prefixCache.mu.RUnlock()

	prefixCache.mu.Lock()
	defer prefixCache.mu.Unlock()

	f, fi, err := openRegularFile(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("geo: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	stamp = fileStamp{info: fi}
	now = time.Now()

	if entry, ok := prefixCache.entries[cacheKey]; ok && entry.matches(stamp, now) {
		return slices.Clone(entry.prefixes), nil
	}

	groups, err := loadGeoIPPrefixesOpen(f, fi.Size(), map[string]struct{}{code: {}})
	if err != nil {
		return nil, fmt.Errorf("geo: stream %s: %w", path, err)
	}
	pfxs := groups[code]

	for k, v := range prefixCache.entries {
		if now.After(v.expiresAt) {
			delete(prefixCache.entries, k)
		}
	}
	prefixCache.entries[cacheKey] = prefixCacheEntry{
		expiresAt: now.Add(prefixCacheTTL),
		stamp:     stamp,
		prefixes:  pfxs,
	}
	return slices.Clone(pfxs), nil
}

// LoadGeoIPPrefixes reads selected GeoIP.dat groups in one pass and returns
// coalesced CIDRs keyed by uppercase code. With no nonempty codes it loads all
// groups. Missing codes are absent. The caller owns the map and slices.
// This path builds no lookup tables and does not populate the prefix cache.
func LoadGeoIPPrefixes(path string, wantedCodes ...string) (map[string][]netip.Prefix, error) {
	f, info, err := openRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return loadGeoIPPrefixesOpen(f, info.Size(), normalizeWantedSet(wantedCodes))
}

// Cache metadata and parsed prefixes must come from the same descriptor.
func loadGeoIPPrefixesOpen(f *os.File, size int64, wanted map[string]struct{}) (map[string][]netip.Prefix, error) {
	if size > DefaultMaxBytes {
		return nil, fmt.Errorf("%w: %s is %d bytes (limit %d)", ErrSizeLimit, f.Name(), size, DefaultMaxBytes)
	}
	groups := make(map[string][]netip.Prefix, len(wanted))
	n, err := streamDatOpenFile(f, size, wanted, func(code string, entry []byte) error {
		if code == "" {
			return fmt.Errorf("%w: empty country_code", errDatCorrupt)
		}
		prefixes := groups[code]
		if err := dispatchGeoIPEntry(code, entry, func(_ string, pfx netip.Prefix) {
			// A typical IPv4 record uses 10 bytes. Cap the initial reservation
			// and only allocate when we actually encounter a prefix.
			if prefixes == nil {
				prefixes = make([]netip.Prefix, 0, min(len(entry)/10, 64<<10))
			}
			prefixes = append(prefixes, pfx)
		}); err != nil {
			return err
		}
		groups[code] = prefixes
		return nil
	})
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: no entries found", errDatCorrupt)
	}
	for code, prefixes := range groups {
		groups[code] = netx.CoalescePrefixes(prefixes)
	}
	return groups, nil
}
