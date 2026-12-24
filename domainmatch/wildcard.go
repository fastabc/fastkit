package domainmatch

import (
	"net"
	"strings"
)

// StripAuthority extracts the host portion without surrounding whitespace,
// port, IPv6 brackets, or a trailing FQDN root dot, with zero heap allocations.
func StripAuthority(authority string) string {
	host := stripPortAndBrackets(strings.TrimSpace(authority))
	return strings.TrimSuffix(host, ".")
}

// NormalizeHost extracts the lowercase host without surrounding whitespace,
// port, IPv6 brackets, or a trailing FQDN root dot. Already-normalized ASCII
// inputs incur zero heap allocations.
func NormalizeHost(authority string) string {
	host := StripAuthority(authority)
	for i := 0; i < len(host); i++ {
		if c := host[i]; c >= 0x80 || c >= 'A' && c <= 'Z' {
			return strings.ToLower(host)
		}
	}
	return host
}

// MatchWildcard enforces RFC 6125 single-label wildcard semantics:
//   - An empty pattern matches any host.
//   - "*.example.com" matches "api.example.com" (exactly one non-empty label
//     without dots) and never "a.b.example.com" or "example.com".
//   - Any other pattern requires exact case-insensitive equality.
func MatchWildcard(pattern, host string) bool {
	if pattern == "" {
		return true
	}
	return MatchWildcardNormalized(StripAuthority(pattern), StripAuthority(host))
}

// MatchWildcardNormalized matches a pre-stripped pattern against a pre-stripped
// host case-insensitively with zero heap allocations.
func MatchWildcardNormalized(normPattern, normHost string) bool {
	if normPattern == "" {
		return true
	}
	if strings.HasPrefix(normPattern, "*.") {
		suffix := normPattern[1:] // ".example.com"
		if len(normHost) <= len(suffix) || !strings.EqualFold(normHost[len(normHost)-len(suffix):], suffix) {
			return false
		}
		leftLabel := normHost[:len(normHost)-len(suffix)]
		return len(leftLabel) > 0 && !strings.ContainsRune(leftLabel, '.')
	}
	return strings.EqualFold(normPattern, normHost)
}

// MatchWildcardAny reports whether host matches at least one pattern in patterns.
func MatchWildcardAny(patterns []string, host string) bool {
	strippedHost := StripAuthority(host)
	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		if MatchWildcardNormalized(StripAuthority(pattern), strippedHost) {
			return true
		}
	}
	return false
}

// ValidatePattern validates an exact FQDN/IP or RFC 6125 leading single-label
// wildcard host pattern (e.g. "*.example.com").
func ValidatePattern(value string) error {
	norm := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(value)), ".")
	wildcard := strings.HasPrefix(norm, "*.")
	name := norm
	if wildcard {
		name = strings.TrimPrefix(norm, "*.")
	}
	if norm == "" || strings.Contains(name, "*") || !validDNSNameOrIP(name) || (wildcard && net.ParseIP(name) != nil) {
		return &InvalidPatternError{Pattern: value}
	}
	return nil
}

// ValidatePatterns validates a slice of host patterns.
func ValidatePatterns(values []string) error {
	for _, value := range values {
		if err := ValidatePattern(value); err != nil {
			return err
		}
	}
	return nil
}

// InvalidPatternError reports a syntactically invalid host pattern.
type InvalidPatternError struct {
	Pattern string
}

func (e *InvalidPatternError) Error() string {
	return `domainmatch: invalid host pattern "` + e.Pattern + `"`
}

func validDNSNameOrIP(name string) bool {
	if ip := net.ParseIP(name); ip != nil {
		return true
	}
	if len(name) == 0 || len(name) > 253 || !strings.Contains(name, ".") {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			b := label[i]
			if (b < 'a' || b > 'z') && (b < '0' || b > '9') && b != '-' {
				return false
			}
		}
	}
	return true
}

func stripPortAndBrackets(host string) string {
	colon := strings.IndexByte(host, ':')
	if colon < 0 {
		return host
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		return host[1 : len(host)-1]
	}
	if host[0] != '[' && strings.IndexByte(host[colon+1:], ':') >= 0 {
		return host
	}
	if name, _, err := net.SplitHostPort(host); err == nil {
		return name
	}
	return host
}
