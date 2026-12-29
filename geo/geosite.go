package geo

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unsafe"

	"github.com/fastabc/fastkit/domainmatch"
)

// SiteEntry exposes the rule breakdown of a single GeoSite category so callers
// can preserve exact, suffix, keyword, and regex semantics when compiling rules.
type SiteEntry struct {
	CombinedRegex *regexp.Regexp
	Full          []string
	Suffixes      []string
	Keywords      []string
	Regexes       []*regexp.Regexp
}

type siteMatcher struct {
	full             map[string]struct{}
	suffixes         map[string]struct{}
	kwAC             *domainmatch.ACMatcher
	keywords         []string
	fallbackKeywords []string
	combinedRegex    *regexp.Regexp
	regexes          []*regexp.Regexp
	regexRaw         []string
}

func (m *siteMatcher) finalize() {
	if len(m.keywords) >= 3 {
		var fbIdx []int
		m.kwAC, fbIdx = domainmatch.BuildAC(m.keywords, false)
		if len(fbIdx) > 0 {
			m.fallbackKeywords = make([]string, len(fbIdx))
			for i, idx := range fbIdx {
				m.fallbackKeywords[i] = m.keywords[idx]
			}
		}
	} else {
		m.fallbackKeywords = m.keywords
	}
	if len(m.regexRaw) >= 2 {
		var b strings.Builder
		for i, expr := range m.regexRaw {
			if i > 0 {
				b.WriteByte('|')
			}
			b.WriteString("(?:")
			b.WriteString(expr)
			b.WriteByte(')')
		}
		if re, err := regexp.Compile(b.String()); err == nil {
			m.combinedRegex = re
			m.regexes = nil
		}
	}
	m.regexRaw = nil
}

func (m *siteMatcher) match(domain string) bool {
	if len(m.full) > 0 {
		if _, ok := m.full[domain]; ok {
			return true
		}
	}
	if len(m.suffixes) > 0 {
		cur := domain
		for {
			if _, ok := m.suffixes[cur]; ok {
				return true
			}
			idx := strings.IndexByte(cur, '.')
			if idx < 0 {
				break
			}
			cur = cur[idx+1:]
		}
	}
	if m.kwAC != nil && m.kwAC.MatchAny(domain) {
		return true
	}
	for _, kw := range m.fallbackKeywords {
		if strings.Contains(domain, kw) {
			return true
		}
	}
	if m.combinedRegex != nil {
		return m.combinedRegex.MatchString(domain)
	}
	for _, re := range m.regexes {
		if re.MatchString(domain) {
			return true
		}
	}
	return false
}

// SiteDB provides lock-free, immutable domain category lookup backed by
// V2Ray/Mihomo GeoSite.dat. Instances are read-only once constructed.
type SiteDB struct {
	sites map[string]*siteMatcher
}

// LoadSiteFile streams V2Ray/Mihomo GeoSite.dat with O(single-category) heap
// memory, skipping unwanted categories via Seek without reading the whole file.
func LoadSiteFile(path string, wantedTags ...string) (*SiteDB, error) {
	wantedUpper := normalizeWantedSet(wantedTags)
	initCap := len(wantedUpper)
	if initCap == 0 {
		initCap = 16
	}
	db := &SiteDB{sites: make(map[string]*siteMatcher, initCap)}
	if _, err := streamDatFile(path, DefaultMaxBytes, wantedUpper, func(tag string, entryBytes []byte) error {
		return db.addEntry(strings.ToLower(tag), entryBytes)
	}); err != nil {
		return nil, fmt.Errorf("geo: load geosite %s: %w", path, err)
	}
	for _, m := range db.sites {
		m.finalize()
	}
	return db, nil
}

// ParseSite decodes a V2Ray/Mihomo GeoSiteList protobuf payload.
func ParseSite(data []byte, wantedTags ...string) (*SiteDB, error) {
	wantedLower := toLowerSet(normalizeWantedSet(wantedTags))
	initCap := len(wantedLower)
	if initCap == 0 {
		initCap = 16
	}
	db := &SiteDB{sites: make(map[string]*siteMatcher, initCap)}
	hasGroup := false
	for len(data) > 0 {
		fieldNum, wireType, n, err := consumeTag(data)
		if err != nil {
			return nil, fmt.Errorf("geo: parse geosite list tag: %w", err)
		}
		data = data[n:]
		if fieldNum == 1 && wireType == wireBytes {
			entryBytes, m, err := consumeBytes(data)
			if err != nil {
				return nil, fmt.Errorf("geo: parse geosite entry bytes: %w", err)
			}
			data = data[m:]
			raw, found, err := findFirstField1Bytes(entryBytes)
			if err != nil {
				return nil, err
			}
			tag := normalizeCategory(string(raw))
			if !found || tag == "" {
				return nil, fmt.Errorf("%w: missing category", errDatCorrupt)
			}
			hasGroup = true
			if _, wanted := wantedLower[tag]; len(wantedLower) == 0 || wanted {
				if err := db.addEntry(tag, entryBytes); err != nil {
					return nil, err
				}
			}
			continue
		}
		m, err := skipProtoBytes(data, wireType)
		if err != nil {
			return nil, err
		}
		data = data[m:]
	}
	if !hasGroup {
		return nil, fmt.Errorf("%w: no groups", errDatCorrupt)
	}
	for _, m := range db.sites {
		m.finalize()
	}
	return db, nil
}

func toLowerSet(upper map[string]struct{}) map[string]struct{} {
	if len(upper) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(upper))
	for k := range upper {
		out[strings.ToLower(k)] = struct{}{}
	}
	return out
}

func (db *SiteDB) addEntry(tag string, scanBuf []byte) error {
	fullCount, suffixCount, arenaBytes, err := countSiteEntry(scanBuf)
	if err != nil {
		return err
	}
	m := db.sites[tag]
	if m == nil {
		m = &siteMatcher{}
		db.sites[tag] = m
	}
	if fullCount > 0 && m.full == nil {
		m.full = make(map[string]struct{}, fullCount)
	}
	if suffixCount > 0 && m.suffixes == nil {
		m.suffixes = make(map[string]struct{}, suffixCount)
	}
	var arena []byte
	if arenaBytes > 0 {
		arena = make([]byte, 0, arenaBytes)
	}

	cur := scanBuf
	for len(cur) > 0 {
		fieldNum, wireType, n, err := consumeTag(cur)
		if err != nil {
			return err
		}
		cur = cur[n:]
		if fieldNum == 2 && wireType == wireBytes {
			rawEntry, sz, err := consumeBytes(cur)
			if err != nil {
				return err
			}
			cur = cur[sz:]
			typ, rawVal, err := parseDomainEntryRaw(rawEntry)
			if err != nil {
				return err
			}
			rawVal = trimSpaceBytes(rawVal)
			if len(rawVal) == 0 {
				continue
			}
			switch typ {
			case DomainTypeFull:
				val, nextArena := internLowerDomain(arena, rawVal)
				arena = nextArena
				m.full[val] = struct{}{}
			case DomainTypeRootDomain:
				val, nextArena := internLowerDomain(arena, rawVal)
				arena = nextArena
				m.suffixes[val] = struct{}{}
			case DomainTypePlain:
				val, nextArena := internLowerDomain(arena, rawVal)
				arena = nextArena
				m.keywords = append(m.keywords, val)
			case DomainTypeRegex:
				// Match DNS names without case sensitivity, but never fold
				// regex source: RE2 escapes such as \D and \P are case-sensitive.
				expr := "(?i)" + string(rawVal)
				// Only independently valid expressions may enter the union:
				// otherwise an unbalanced branch can escape its grouping.
				if re, err := regexp.Compile(expr); err == nil {
					m.regexes = append(m.regexes, re)
					m.regexRaw = append(m.regexRaw, expr)
				}
			}
			continue
		}
		sz, err := skipProtoBytes(cur, wireType)
		if err != nil {
			return err
		}
		cur = cur[sz:]
	}
	return nil
}

func countSiteEntry(scanBuf []byte) (fullCount, suffixCount, arenaBytes int, err error) {
	cur := scanBuf
	for len(cur) > 0 {
		fieldNum, wireType, n, cerr := consumeTag(cur)
		if cerr != nil {
			return 0, 0, 0, cerr
		}
		cur = cur[n:]
		if fieldNum == 2 && wireType == wireBytes {
			rawEntry, sz, serr := consumeBytes(cur)
			if serr != nil {
				return 0, 0, 0, serr
			}
			cur = cur[sz:]
			typ, rawVal, perr := parseDomainEntryRaw(rawEntry)
			if perr != nil {
				return 0, 0, 0, perr
			}
			rawVal = trimSpaceBytes(rawVal)
			if len(rawVal) == 0 {
				continue
			}
			switch typ {
			case DomainTypeFull:
				fullCount++
				arenaBytes += len(rawVal)
			case DomainTypeRootDomain:
				suffixCount++
				arenaBytes += len(rawVal)
			case DomainTypePlain:
				arenaBytes += len(rawVal)
			}
			continue
		}
		sz, serr := skipProtoBytes(cur, wireType)
		if serr != nil {
			return 0, 0, 0, serr
		}
		cur = cur[sz:]
	}
	return fullCount, suffixCount, arenaBytes, nil
}

// Match reports whether domain belongs to category (case-insensitive).
func (db *SiteDB) Match(domain, category string) bool {
	if db == nil {
		return false
	}
	m := db.sites[normalizeCategory(category)]
	if m == nil {
		return false
	}
	d := domainmatch.NormalizeDomain(domain)
	if d == "" {
		return false
	}
	return m.match(d)
}

// Categories returns sorted loaded category names.
func (db *SiteDB) Categories() []string {
	if db == nil {
		return nil
	}
	out := make([]string, 0, len(db.sites))
	for k := range db.sites {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// CategoryMeta returns entry counts and compiled regexes without allocating
// intermediate []string slices for full or suffix domain sets.
func (db *SiteDB) CategoryMeta(category string) (fullCount, suffixCount, keywordCount int, combinedRegex *regexp.Regexp, regexes []*regexp.Regexp, ok bool) {
	if db == nil {
		return 0, 0, 0, nil, nil, false
	}
	m := db.sites[normalizeCategory(category)]
	if m == nil {
		return 0, 0, 0, nil, nil, false
	}
	combinedRegex, regexes = m.copyRegexes()
	return len(m.full), len(m.suffixes), len(m.keywords), combinedRegex, regexes, true
}

func (m *siteMatcher) copyRegexes() (*regexp.Regexp, []*regexp.Regexp) {
	// Callers may configure a returned Regexp (Longest, UnmarshalText).
	// The compiled program is shared, not the mutable Regexp or its slice.
	if m.combinedRegex != nil {
		return m.combinedRegex.Copy(), nil //nolint:staticcheck // A caller may set Longest on its independent copy.
	}
	regexes := slices.Clone(m.regexes)
	for i, re := range regexes {
		regexes[i] = re.Copy() //nolint:staticcheck // A caller may set Longest on its independent copy.
	}
	return nil, regexes
}

// ForEachDomain streams domain entries for category without allocating
// intermediate []string slices.
func (db *SiteDB) ForEachDomain(category string, fn func(kind uint8, value string)) bool {
	if db == nil || fn == nil {
		return false
	}
	m := db.sites[normalizeCategory(category)]
	if m == nil {
		return false
	}
	for d := range m.full {
		fn(DomainTypeFull, d)
	}
	for d := range m.suffixes {
		fn(DomainTypeRootDomain, d)
	}
	for _, kw := range m.keywords {
		fn(DomainTypePlain, kw)
	}
	return true
}

// ForEachEntry streams full, suffix, and keyword entries for category to typed
// callbacks without allocating intermediate []string slices.
func (db *SiteDB) ForEachEntry(category string, onFull, onSuffix, onKeyword func(string)) bool {
	if db == nil {
		return false
	}
	m := db.sites[normalizeCategory(category)]
	if m == nil {
		return false
	}
	if onFull != nil {
		for d := range m.full {
			onFull(d)
		}
	}
	if onSuffix != nil {
		for d := range m.suffixes {
			onSuffix(d)
		}
	}
	if onKeyword != nil {
		for _, kw := range m.keywords {
			onKeyword(kw)
		}
	}
	return true
}

// Entry returns a copy of the rule breakdown for category.
func (db *SiteDB) Entry(category string) (SiteEntry, bool) {
	if db == nil {
		return SiteEntry{}, false
	}
	m := db.sites[normalizeCategory(category)]
	if m == nil {
		return SiteEntry{}, false
	}
	var entry SiteEntry
	if len(m.full) > 0 {
		entry.Full = make([]string, 0, len(m.full))
		for d := range m.full {
			entry.Full = append(entry.Full, d)
		}
	}
	if len(m.suffixes) > 0 {
		entry.Suffixes = make([]string, 0, len(m.suffixes))
		for d := range m.suffixes {
			entry.Suffixes = append(entry.Suffixes, d)
		}
	}
	if len(m.keywords) > 0 {
		entry.Keywords = append([]string(nil), m.keywords...)
	}
	entry.CombinedRegex, entry.Regexes = m.copyRegexes()
	return entry, true
}

func normalizeCategory(s string) string {
	if s == "" {
		return ""
	}
	if s[0] <= ' ' || s[0] >= 0x80 || s[len(s)-1] <= ' ' || s[len(s)-1] >= 0x80 {
		s = strings.TrimSpace(s)
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || (c >= 'A' && c <= 'Z') {
			return strings.ToLower(s)
		}
	}
	return s
}

func internLowerDomain(arena []byte, raw []byte) (string, []byte) {
	for i := 0; i < len(raw); i++ {
		if raw[i] >= 0x80 {
			return strings.ToLower(string(raw)), arena
		}
	}
	start := len(arena)
	arena = append(arena, raw...)
	for i := start; i < len(arena); i++ {
		c := arena[i]
		if c >= 'A' && c <= 'Z' {
			arena[i] = c + ('a' - 'A')
		}
	}
	return unsafe.String(&arena[start], len(raw)), arena
}
