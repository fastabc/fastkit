package ruleset

import (
	"net/netip"
	"strings"

	"github.com/fastabc/fastkit/domainmatch"
	"github.com/fastabc/fastkit/netx"
)

// Stats reports the compiled sizes of a Matcher.
type Stats struct {
	HostExact     int
	HostSubdomain int
	HostKeywords  int
	IPRanges      int
}

// Matcher combines immutable hostname and IP sets. It does not choose actions.
type Matcher struct {
	hosts *HostSet
	ips   *IPSet
}

// Compile builds an immutable Matcher from rs.
// Callers compiling untrusted input should prefer CompileChecked.
func (rs *RuleSet) Compile() *Matcher {
	m, err := rs.CompileChecked()
	if err != nil {
		panic(err)
	}
	return m
}

// CompileChecked builds an immutable Matcher from rs and returns an explicit
// error if any domain index exceeds length or capacity limits.
func (rs *RuleSet) CompileChecked() (*Matcher, error) {
	if rs == nil {
		return &Matcher{}, nil
	}
	hosts, err := CompileHostSetChecked(rs.HostExact, rs.HostSubdomain, rs.HostKeywords)
	if err != nil {
		return nil, err
	}
	return &Matcher{
		hosts: hosts,
		ips:   CompileIPSet(rs.IPCIDRs),
	}, nil
}

// Stats returns the compiled entry counts.
func (m *Matcher) Stats() Stats {
	if m == nil || m.hosts == nil {
		return Stats{}
	}
	return Stats{
		HostExact:     m.hosts.exact.Len(),
		HostSubdomain: m.hosts.subdomains.Len(),
		HostKeywords:  m.hosts.keywordCount,
		IPRanges:      m.ips.Len(),
	}
}

// MatchHost matches a domain name or a host:port authority against the host set.
func (m *Matcher) MatchHost(host string) bool {
	if m == nil {
		return false
	}
	// Bare domains retain the normalization and allocation behavior of HostSet.
	// An actual authority must be well-formed before any host can match.
	if strings.ContainsAny(host, ":[]") {
		a, err := netx.ParseAuthority(strings.TrimSpace(host), netx.AuthorityOptions{AllowBareIPv6: true, AllowTrailingDot: true})
		if err != nil {
			return false
		}
		host = a.Host
	}
	return m.hosts.MatchNormalized(domainmatch.NormalizeDomain(host))
}

// MatchIP reports whether addr matches any compiled IP/CIDR rule.
func (m *Matcher) MatchIP(addr netip.Addr) bool {
	return m != nil && m.ips.Contains(addr)
}
