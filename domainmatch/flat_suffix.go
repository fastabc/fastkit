package domainmatch

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strings"
)

// MaxDomainBytes is the maximum byte length representable in a flatSuffixSlot.
const MaxDomainBytes = math.MaxUint16

var (
	// ErrDomainTooLong indicates a key exceeds MaxDomainBytes.
	ErrDomainTooLong = errors.New("domainmatch: domain exceeds maximum length")
	// ErrArenaOverflow indicates cumulative key bytes exceed uint32 indexing.
	ErrArenaOverflow = errors.New("domainmatch: arena size exceeds uint32 capacity")
	// ErrTooManyEntries indicates the slot table size would overflow.
	ErrTooManyEntries = errors.New("domainmatch: entry count exceeds slot table capacity")
)

type flatSuffixSlot struct {
	hash   uint64 // 0 indicates empty slot (valid hashes are guaranteed non-zero)
	off    uint32 // start offset in arena
	length uint16 // domain byte length
	val    uint32 // associated metadata ID
}

// FlatSuffixIndex is an immutable, pointer-free domain suffix hash index.
// Because its backing storage consists solely of a contiguous []byte arena and
// a value-type []flatSuffixSlot slice, the Go garbage collector marks both
// spans as noscan and skips scanning them completely on every GC cycle.
type FlatSuffixIndex struct {
	arena []byte
	count int
	mask  uint64
	slots []flatSuffixSlot
}

func fnv64aNonZero(s string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= prime64
	}
	if h == 0 {
		return 1
	}
	return h
}

// FreezeExactMap compiles a build-time map[string]uint32 into a pointer-free
// FlatSuffixIndex suitable for lock-free exact lookups with zero GC scan cost.
// Callers that accept untrusted input should prefer TryFreezeExactMap.
func FreezeExactMap(m map[string]uint32) *FlatSuffixIndex {
	idx, err := TryFreezeExactMap(m)
	if err != nil {
		panic(err)
	}
	return idx
}

// TryFreezeExactMap compiles a build-time map[string]uint32 and returns an
// explicit error instead of truncating or skipping entries when capacity bounds
// are exceeded.
func TryFreezeExactMap(m map[string]uint32) (*FlatSuffixIndex, error) {
	if len(m) == 0 {
		return &FlatSuffixIndex{}, nil
	}
	return freezeEntriesChecked(len(m), func(fn func(k string, v uint32)) {
		for k, v := range m {
			fn(k, v)
		}
	})
}

// FreezeExactSet compiles a slice of domains into a pointer-free FlatSuffixIndex
// for lock-free exact lookups. Duplicate or empty entries are deduplicated.
// Callers that accept untrusted input should prefer TryFreezeExactSet.
func FreezeExactSet(domains []string) *FlatSuffixIndex {
	idx, err := TryFreezeExactSet(domains)
	if err != nil {
		panic(err)
	}
	return idx
}

// TryFreezeExactSet compiles domains into a pointer-free FlatSuffixIndex and
// returns an explicit error on length or capacity overflow.
func TryFreezeExactSet(domains []string) (*FlatSuffixIndex, error) {
	if len(domains) == 0 {
		return &FlatSuffixIndex{}, nil
	}
	uniq := make(map[string]struct{}, len(domains))
	for _, d := range domains {
		if norm := NormalizeDomain(d); norm != "" {
			if len(norm) > MaxDomainBytes {
				return nil, fmt.Errorf("%w: %d > %d", ErrDomainTooLong, len(norm), MaxDomainBytes)
			}
			uniq[norm] = struct{}{}
		}
	}
	if len(uniq) == 0 {
		return &FlatSuffixIndex{}, nil
	}
	return freezeEntriesChecked(len(uniq), func(fn func(k string, v uint32)) {
		for k := range uniq {
			fn(k, 0)
		}
	})
}

// FreezeSuffixMap compiles a build-time SuffixMap[uint32] into a pointer-free
// FlatSuffixIndex suitable for lock-free concurrent reads with zero GC scan cost.
// Callers that accept untrusted input should prefer TryFreezeSuffixMap.
func FreezeSuffixMap(m *SuffixMap[uint32]) *FlatSuffixIndex {
	idx, err := TryFreezeSuffixMap(m)
	if err != nil {
		panic(err)
	}
	return idx
}

// TryFreezeSuffixMap compiles a SuffixMap[uint32] and returns an explicit error
// on length or capacity overflow.
func TryFreezeSuffixMap(m *SuffixMap[uint32]) (*FlatSuffixIndex, error) {
	if m == nil || len(m.entries) == 0 {
		return &FlatSuffixIndex{}, nil
	}
	return freezeEntriesChecked(len(m.entries), func(fn func(k string, v uint32)) {
		for k, v := range m.entries {
			fn(k, v)
		}
	})
}

// FreezeSuffixSet compiles a build-time SuffixMap[struct{}] into a pointer-free
// FlatSuffixIndex. Callers that accept untrusted input should prefer TryFreezeSuffixSet.
func FreezeSuffixSet(m *SuffixMap[struct{}]) *FlatSuffixIndex {
	idx, err := TryFreezeSuffixSet(m)
	if err != nil {
		panic(err)
	}
	return idx
}

// TryFreezeSuffixSet compiles a SuffixMap[struct{}] and returns an explicit error
// on length or capacity overflow.
func TryFreezeSuffixSet(m *SuffixMap[struct{}]) (*FlatSuffixIndex, error) {
	if m == nil || len(m.entries) == 0 {
		return &FlatSuffixIndex{}, nil
	}
	return freezeEntriesChecked(len(m.entries), func(fn func(k string, v uint32)) {
		for k := range m.entries {
			fn(k, 0)
		}
	})
}

func freezeEntriesChecked(n int, iter func(fn func(k string, v uint32))) (*FlatSuffixIndex, error) {
	if n < 0 || n > (math.MaxInt/3) {
		return nil, fmt.Errorf("%w: %d", ErrTooManyEntries, n)
	}
	needed := uint(n*3/2) + 1
	shift := bits.Len(needed)
	if shift >= bits.UintSize-1 {
		return nil, fmt.Errorf("%w: %d", ErrTooManyEntries, n)
	}
	capSlots := 1 << shift
	if capSlots < 16 {
		capSlots = 16
	}

	var totalBytes uint64
	var boundErr error
	iter(func(k string, _ uint32) {
		if boundErr != nil || len(k) == 0 {
			return
		}
		if len(k) > MaxDomainBytes {
			boundErr = fmt.Errorf("%w: %d > %d", ErrDomainTooLong, len(k), MaxDomainBytes)
			return
		}
		if maxArena := uint64(min(int64(math.MaxInt), int64(math.MaxUint32))); totalBytes > maxArena-uint64(len(k)) {
			boundErr = fmt.Errorf("%w: > %d bytes", ErrArenaOverflow, maxArena)
			return
		}
		totalBytes += uint64(len(k))
	})
	if boundErr != nil {
		return nil, boundErr
	}

	idx := &FlatSuffixIndex{
		arena: make([]byte, 0, int(totalBytes)),
		mask:  uint64(capSlots - 1),
		slots: make([]flatSuffixSlot, capSlots),
	}
	iter(func(k string, v uint32) {
		if len(k) == 0 {
			return
		}
		off := uint32(len(idx.arena))
		idx.arena = append(idx.arena, k...)
		h := fnv64aNonZero(k)
		pos := h & idx.mask
		for idx.slots[pos].hash != 0 {
			pos = (pos + 1) & idx.mask
		}
		idx.slots[pos] = flatSuffixSlot{
			hash:   h,
			off:    off,
			length: uint16(len(k)),
			val:    v,
		}
		idx.count++
	})
	return idx, nil
}

// Len returns the number of registered domains/suffixes.
func (f *FlatSuffixIndex) Len() int {
	if f == nil {
		return 0
	}
	return f.count
}

func (f *FlatSuffixIndex) lookup(key string) (uint32, bool) {
	if f == nil || len(f.slots) == 0 {
		return 0, false
	}
	h := fnv64aNonZero(key)
	pos := h & f.mask
	for {
		s := f.slots[pos]
		if s.hash == 0 {
			return 0, false
		}
		if s.hash == h && int(s.length) == len(key) &&
			string(f.arena[s.off:s.off+uint32(s.length)]) == key {
			return s.val, true
		}
		pos = (pos + 1) & f.mask
	}
}

// LookupExact looks up an exact normalized domain key without suffix stripping.
func (f *FlatSuffixIndex) LookupExact(domain string) (uint32, bool) {
	if f == nil || f.count == 0 {
		return 0, false
	}
	return f.lookup(domain)
}

// HasExact reports whether the normalized domain is an exact member.
func (f *FlatSuffixIndex) HasExact(domain string) bool {
	if f == nil || f.count == 0 {
		return false
	}
	s := NormalizeDomain(domain)
	if s == "" {
		return false
	}
	_, ok := f.lookup(s)
	return ok
}

// Has reports whether domain or any of its parent suffixes is present.
func (f *FlatSuffixIndex) Has(domain string) bool {
	_, _, ok := f.MatchLongest(domain)
	return ok
}

// HasStrictSubdomain reports whether any strict parent suffix of domain
// (excluding domain itself) is present.
func (f *FlatSuffixIndex) HasStrictSubdomain(domain string) bool {
	if f == nil || f.count == 0 {
		return false
	}
	return f.HasStrictSubdomainNormalized(NormalizeDomain(domain))
}

// HasStrictSubdomainNormalized is HasStrictSubdomain for an already normalized
// domain. Like LookupExact, it does not normalize the input.
func (f *FlatSuffixIndex) HasStrictSubdomainNormalized(s string) bool {
	if f == nil || f.count == 0 {
		return false
	}
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return false
	}
	s = s[dot+1:]
	for s != "" {
		if _, hit := f.lookup(s); hit {
			return true
		}
		dot = strings.IndexByte(s, '.')
		if dot < 0 {
			break
		}
		s = s[dot+1:]
	}
	return false
}

// MatchLongest returns the longest (most specific) matching suffix and its value.
func (f *FlatSuffixIndex) MatchLongest(domain string) (key string, val uint32, ok bool) {
	if f == nil || f.count == 0 {
		return "", 0, false
	}
	s := NormalizeDomain(domain)
	for s != "" {
		if v, hit := f.lookup(s); hit {
			return s, v, true
		}
		dot := strings.IndexByte(s, '.')
		if dot < 0 {
			break
		}
		s = s[dot+1:]
	}
	return "", 0, false
}

// MatchBest scans all matching suffixes of domain and returns the best value
// according to better(candidate, currentBest). If stopAt is non-nil and returns
// true for the current best value, scanning stops early.
func (f *FlatSuffixIndex) MatchBest(domain string, better func(a, b uint32) bool, stopAt func(uint32) bool) (key string, best uint32, ok bool) {
	if f == nil || f.count == 0 {
		return "", 0, false
	}
	s := NormalizeDomain(domain)
	for s != "" {
		if v, hit := f.lookup(s); hit {
			if !ok || better(v, best) {
				best, key, ok = v, s, true
				if stopAt != nil && stopAt(best) {
					return key, best, true
				}
			}
		}
		dot := strings.IndexByte(s, '.')
		if dot < 0 {
			break
		}
		s = s[dot+1:]
	}
	return key, best, ok
}
