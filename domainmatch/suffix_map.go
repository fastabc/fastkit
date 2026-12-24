package domainmatch

import "strings"

// SuffixMap performs memory-compact, zero-allocation domain suffix matching
// backed by a flat map keyed by normalized domain strings.
type SuffixMap[V any] struct {
	entries map[string]V
}

// NewSuffixMap creates a SuffixMap with an optional capacity hint.
func NewSuffixMap[V any](capHint int) *SuffixMap[V] {
	if capHint <= 0 {
		return &SuffixMap[V]{entries: make(map[string]V)}
	}
	return &SuffixMap[V]{entries: make(map[string]V, capHint)}
}

// Grow pre-sizes the underlying map when it is still empty.
func (m *SuffixMap[V]) Grow(n int) {
	if m == nil || n <= 0 || len(m.entries) > 0 {
		return
	}
	m.entries = make(map[string]V, n)
}

// Put inserts domain with val. When domain already exists and keep is non-nil,
// keep(prev, val) chooses the stored value.
func (m *SuffixMap[V]) Put(domain string, val V, keep func(prev, next V) V) {
	key := NormalizeDomain(domain)
	if key == "" {
		return
	}
	if m.entries == nil {
		m.entries = make(map[string]V)
	}
	if prev, ok := m.entries[key]; ok && keep != nil {
		m.entries[key] = keep(prev, val)
		return
	}
	m.entries[key] = val
}

// Has reports whether domain or any of its parent suffixes is present.
func (m *SuffixMap[V]) Has(domain string) bool {
	_, _, ok := m.MatchLongest(domain)
	return ok
}

// MatchLongest returns the longest (most specific) matching suffix and its value.
func (m *SuffixMap[V]) MatchLongest(domain string) (key string, val V, ok bool) {
	if m == nil || len(m.entries) == 0 {
		return "", val, false
	}
	s := NormalizeDomain(domain)
	for s != "" {
		if v, hit := m.entries[s]; hit {
			return s, v, true
		}
		dot := strings.IndexByte(s, '.')
		if dot < 0 {
			break
		}
		s = s[dot+1:]
	}
	return "", val, false
}

// MatchBest scans all matching suffixes of domain and returns the best value
// according to better(candidate, currentBest). If stopAt is non-nil and returns
// true for the current best value, scanning stops early.
func (m *SuffixMap[V]) MatchBest(domain string, better func(a, b V) bool, stopAt func(V) bool) (key string, best V, ok bool) {
	if m == nil || len(m.entries) == 0 {
		return "", best, false
	}
	s := NormalizeDomain(domain)
	for s != "" {
		if v, hit := m.entries[s]; hit {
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

// Len returns the number of registered domain suffixes.
func (m *SuffixMap[V]) Len() int {
	if m == nil {
		return 0
	}
	return len(m.entries)
}

// NormalizeDomain trims surrounding whitespace and dots, lowercases ASCII/UTF-8
// characters when needed, and collapses consecutive dots. Already-normalized
// ASCII domains incur zero allocations.
func NormalizeDomain(domain string) string {
	if domain == "" {
		return ""
	}
	if domain[0] <= ' ' || domain[0] >= 0x80 || domain[len(domain)-1] <= ' ' || domain[len(domain)-1] >= 0x80 {
		domain = strings.TrimSpace(domain)
		if domain == "" {
			return ""
		}
	}
	if domain[0] == '.' || domain[len(domain)-1] == '.' {
		domain = strings.Trim(domain, ".")
		if domain == "" {
			return ""
		}
	}
	needsLower := false
	hasDoubleDot := false
	prevDot := false
	for i := 0; i < len(domain); i++ {
		c := domain[i]
		if c >= 0x80 || (c >= 'A' && c <= 'Z') {
			needsLower = true
		}
		if c == '.' {
			if prevDot {
				hasDoubleDot = true
			}
			prevDot = true
		} else {
			prevDot = false
		}
	}
	if needsLower {
		domain = strings.ToLower(domain)
	}
	if !hasDoubleDot {
		return domain
	}
	parts := strings.Split(domain, ".")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ".")
}
