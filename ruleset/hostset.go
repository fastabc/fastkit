package ruleset

import (
	"strings"

	"github.com/fastabc/fastkit/domainmatch"
)

// HostSet is an immutable hostname membership set. Its zero value is empty.
// To match a suffix including its apex, add the name to both exact and subdomains.
type HostSet struct {
	exact        *domainmatch.FlatSuffixIndex
	subdomains   *domainmatch.FlatSuffixIndex
	ac           *domainmatch.ACMatcher
	fallback     []string
	keywordCount int
}

// CompileHostSet builds exact and strict-subdomain indexes and a keyword matcher.
// Duplicate and empty patterns are ignored. Inputs are not retained.
// Callers compiling untrusted input should prefer CompileHostSetChecked.
func CompileHostSet(exact, subdomains, keywords []string) *HostSet {
	s, err := CompileHostSetChecked(exact, subdomains, keywords)
	if err != nil {
		panic(err)
	}
	return s
}

// CompileHostSetChecked builds a HostSet and returns an explicit error if any
// domain exceeds domainmatch capacity bounds.
func CompileHostSetChecked(exact, subdomains, keywords []string) (*HostSet, error) {
	exactIdx, err := domainmatch.TryFreezeExactSet(exact)
	if err != nil {
		return nil, err
	}
	subIdx, err := domainmatch.TryFreezeExactSet(subdomains)
	if err != nil {
		return nil, err
	}
	s := &HostSet{
		exact:      exactIdx,
		subdomains: subIdx,
	}
	unique := make([]string, 0, len(keywords))
	seen := make(map[string]struct{}, len(keywords))
	for _, kw := range keywords {
		kw = strings.ToLower(strings.TrimSpace(kw))
		if kw == "" {
			continue
		}
		if _, ok := seen[kw]; ok {
			continue
		}
		seen[kw] = struct{}{}
		unique = append(unique, kw)
	}
	s.keywordCount = len(unique)
	var fallback []int
	s.ac, fallback = domainmatch.BuildAC(unique, false)
	s.fallback = make([]string, 0, len(fallback))
	for _, idx := range fallback {
		s.fallback = append(s.fallback, unique[idx])
	}
	return s, nil
}

// Match normalizes a bare domain and checks membership. It does not parse ports
// or apply IDNA conversion; callers with authorities should parse them first.
func (s *HostSet) Match(host string) bool {
	return s.MatchNormalized(domainmatch.NormalizeDomain(host))
}

// MatchNormalized checks a domain already normalized with NormalizeDomain.
// It performs no normalization or allocations.
func (s *HostSet) MatchNormalized(host string) bool {
	if s == nil || host == "" {
		return false
	}
	if _, ok := s.exact.LookupExact(host); ok {
		return true
	}
	if s.subdomains.HasStrictSubdomainNormalized(host) || s.ac.MatchAny(host) {
		return true
	}
	for _, kw := range s.fallback {
		if strings.Contains(host, kw) {
			return true
		}
	}
	return false
}
