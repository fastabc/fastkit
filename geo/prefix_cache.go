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
	modTime   time.Time
	size      int64
	prefixes  []netip.Prefix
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

	info, err := os.Stat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("geo: stat %s: %w", path, err)
	}
	mtime, size := info.ModTime(), info.Size()
	now := time.Now()

	prefixCache.mu.RLock()
	if entry, ok := prefixCache.entries[cacheKey]; ok && entry.modTime.Equal(mtime) && entry.size == size && now.Before(entry.expiresAt) {
		out := slices.Clone(entry.prefixes)
		prefixCache.mu.RUnlock()
		return out, nil
	}
	prefixCache.mu.RUnlock()

	prefixCache.mu.Lock()
	defer prefixCache.mu.Unlock()

	fi, err := os.Stat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("geo: stat %s: %w", path, err)
	}
	mtime, size = fi.ModTime(), fi.Size()
	now = time.Now()

	if entry, ok := prefixCache.entries[cacheKey]; ok && entry.modTime.Equal(mtime) && entry.size == size && now.Before(entry.expiresAt) {
		return slices.Clone(entry.prefixes), nil
	}

	var rawPfxs []netip.Prefix
	wanted := map[string]struct{}{code: {}}
	if err := StreamGeoIPFile(cleanPath, wanted, func(_ string, pfx netip.Prefix) {
		rawPfxs = append(rawPfxs, pfx)
	}); err != nil {
		return nil, fmt.Errorf("geo: stream %s: %w", path, err)
	}
	pfxs := netx.CoalescePrefixes(rawPfxs)

	for k, v := range prefixCache.entries {
		if now.After(v.expiresAt) {
			delete(prefixCache.entries, k)
		}
	}
	prefixCache.entries[cacheKey] = prefixCacheEntry{
		expiresAt: now.Add(prefixCacheTTL),
		modTime:   mtime,
		size:      size,
		prefixes:  pfxs,
	}
	return slices.Clone(pfxs), nil
}
