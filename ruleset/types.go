package ruleset

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/fastabc/fastkit/netx"
)

// Format identifies the external or canonical serialization format of a rule set.
type Format string

const (
	FormatAuto           Format = "auto"
	FormatCanonicalJSON  Format = "json"
	FormatSingBox        Format = "sing-box"
	FormatClashDomain    Format = "clash-domain"
	FormatClashIPCIDR    Format = "clash-ipcidr"
	FormatClashClassical Format = "clash-classical"
)

// ParseOptions controls strictness and optional capabilities when importing
// external rule sets.
type ParseOptions struct {
	// MaxInputBytes bounds the complete source (zero uses DefaultMaxInputBytes).
	MaxInputBytes int64
	// Strict rejects unsupported directives (such as GEOIP, PROCESS-NAME,
	// domain_regex, logical, invert) instead of skipping them.
	Strict bool
	// AllowKeywords permits host_keywords, DOMAIN-KEYWORD and domain_keyword entries.
	// When false, keyword entries are treated as unsupported.
	AllowKeywords bool
	// MaxKeywords caps the number of keyword entries when AllowKeywords is true.
	// Zero uses the default limit (256).
	MaxKeywords int
}

const defaultMaxKeywords = 256

func (o ParseOptions) maxKeywords() int {
	if o.MaxKeywords > 0 {
		return o.MaxKeywords
	}
	return defaultMaxKeywords
}

// SkippedRule records one rule skipped during non-strict parsing.
type SkippedRule struct {
	Line   int
	Raw    string
	Reason string
}

// ParseReport summarizes the outcome of a Parse call.
type ParseReport struct {
	Format  Format
	Added   int
	Skipped []SkippedRule
}

// RuleSet is the canonical, direction-agnostic intermediate representation (IR)
// for host and IP filtering rules.
//
// Suffix semantics are normalized explicitly:
//   - HostExact matches only the exact normalized host ("example.com").
//   - HostSubdomain matches only strict subdomains ("*.example.com", excluding
//     the apex "example.com" itself).
//
// Importers map inclusive suffix rules (Clash DOMAIN-SUFFIX / +.example.com and
// sing-box domain_suffix without a leading dot) into both HostExact and
// HostSubdomain so runtime matching has zero ambiguity.
type RuleSet struct {
	Name          string         `json:"name,omitempty"`
	HostExact     []string       `json:"host_exact,omitempty"`
	HostSubdomain []string       `json:"host_subdomain,omitempty"`
	HostKeywords  []string       `json:"host_keywords,omitempty"`
	IPCIDRs       []netip.Prefix `json:"ip_cidrs,omitempty"`
}

// AddHostExact adds an exact host rule (normalized lowercase, stripped dots).
func (rs *RuleSet) AddHostExact(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	rs.HostExact = append(rs.HostExact, h)
	return true
}

// AddHostSubdomain adds a strict subdomain suffix rule (matches *.host only).
func (rs *RuleSet) AddHostSubdomain(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	rs.HostSubdomain = append(rs.HostSubdomain, h)
	return true
}

// AddHostSuffixInclusive adds a rule matching both host and all subdomains.
func (rs *RuleSet) AddHostSuffixInclusive(host string) bool {
	h := normalizeHost(host)
	if h == "" {
		return false
	}
	rs.HostExact = append(rs.HostExact, h)
	rs.HostSubdomain = append(rs.HostSubdomain, h)
	return true
}

// AddHostKeyword adds a lowercased substring keyword rule.
func (rs *RuleSet) AddHostKeyword(kw string) bool {
	kw = strings.ToLower(strings.TrimSpace(kw))
	if kw == "" {
		return false
	}
	rs.HostKeywords = append(rs.HostKeywords, kw)
	return true
}

// AddIPCIDR parses and adds a CIDR prefix or bare IP address (normalized via
// netx.ParsePrefixOrAddr so <96-bit IPv4-mapped IPv6 prefixes remain IPv6).
func (rs *RuleSet) AddIPCIDR(raw string) error {
	pfx, err := netx.ParsePrefixOrAddr(raw)
	if err != nil {
		return fmt.Errorf("ruleset: %w", err)
	}
	rs.IPCIDRs = append(rs.IPCIDRs, pfx)
	return nil
}

// Merge appends all entries from other into rs.
func (rs *RuleSet) Merge(other *RuleSet) {
	if rs == nil || other == nil {
		return
	}
	rs.HostExact = append(rs.HostExact, other.HostExact...)
	rs.HostSubdomain = append(rs.HostSubdomain, other.HostSubdomain...)
	rs.HostKeywords = append(rs.HostKeywords, other.HostKeywords...)
	rs.IPCIDRs = append(rs.IPCIDRs, other.IPCIDRs...)
}

// Deduplicate sorts and removes duplicate entries in place for deterministic
// serialization and comparison.
func (rs *RuleSet) Deduplicate() {
	if rs == nil {
		return
	}
	rs.HostExact = dedupStrings(rs.HostExact)
	rs.HostSubdomain = dedupStrings(rs.HostSubdomain)
	rs.HostKeywords = dedupStrings(rs.HostKeywords)
	if len(rs.IPCIDRs) > 1 {
		slices.SortFunc(rs.IPCIDRs, comparePrefix)
		rs.IPCIDRs = slices.Compact(rs.IPCIDRs)
	}
}

func dedupStrings(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	slices.Sort(in)
	return slices.Compact(in)
}

func comparePrefix(a, b netip.Prefix) int {
	if c := a.Addr().Compare(b.Addr()); c != 0 {
		return c
	}
	if a.Bits() < b.Bits() {
		return -1
	}
	if a.Bits() > b.Bits() {
		return 1
	}
	return 0
}

func normalizeHost(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, ".")
	if s == "" || strings.ContainsAny(s, " \t\r\n/*?\\") {
		return ""
	}
	return strings.ToLower(s)
}
