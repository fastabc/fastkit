package ruleset

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"strings"

	"github.com/fastabc/fastkit/iox"
)

// DefaultMaxInputBytes bounds ruleset source files when no explicit limit is set.
const DefaultMaxInputBytes int64 = 64 << 20

// Parse reads a rule set from r in the specified format (or detects it when
// format is FormatAuto or empty) and normalizes it into the canonical RuleSet IR.
func Parse(r io.Reader, format Format, opts ParseOptions) (*RuleSet, *ParseReport, error) {
	max := opts.MaxInputBytes
	if max == 0 {
		max = DefaultMaxInputBytes
	}
	data, err := iox.ReadAllMax(r, max)
	if err != nil {
		return nil, nil, fmt.Errorf("ruleset: read input: %w", err)
	}
	if format == "" || format == FormatAuto {
		format = detectFormat(data)
	}
	switch format {
	case FormatCanonicalJSON:
		return parseCanonicalJSON(data)
	case FormatSingBox:
		return parseSingBoxJSON(data, opts)
	case FormatClashDomain, FormatClashIPCIDR, FormatClashClassical:
		return parseClashLines(data, format, opts)
	default:
		return nil, nil, fmt.Errorf("ruleset: unknown format %q", format)
	}
}

func parseCanonicalJSON(data []byte) (*RuleSet, *ParseReport, error) {
	var raw struct {
		Name          string   `json:"name,omitempty"`
		HostExact     []string `json:"host_exact,omitempty"`
		HostSubdomain []string `json:"host_subdomain,omitempty"`
		HostKeywords  []string `json:"host_keywords,omitempty"`
		IPCIDRs       []string `json:"ip_cidrs,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return nil, nil, fmt.Errorf("ruleset: decode canonical json: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, nil, fmt.Errorf("ruleset: decode canonical json: unexpected trailing data")
	}
	rs := &RuleSet{Name: raw.Name}
	rep := &ParseReport{Format: FormatCanonicalJSON}
	for _, h := range raw.HostExact {
		if rs.AddHostExact(h) {
			rep.Added++
		}
	}
	for _, h := range raw.HostSubdomain {
		if rs.AddHostSubdomain(h) {
			rep.Added++
		}
	}
	for _, kw := range raw.HostKeywords {
		if rs.AddHostKeyword(kw) {
			rep.Added++
		}
	}
	for _, c := range raw.IPCIDRs {
		if err := rs.AddIPCIDR(c); err != nil {
			return nil, nil, err
		}
		rep.Added++
	}
	return rs, rep, nil
}

func detectFormat(data []byte) Format {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var probe map[string]json.RawMessage
		if json.Unmarshal(trimmed, &probe) == nil {
			if _, hasRules := probe["rules"]; hasRules {
				return FormatSingBox
			}
			if _, hasVer := probe["version"]; hasVer {
				return FormatSingBox
			}
			return FormatCanonicalJSON
		}
	}

	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	hasComma := false
	ipCount := 0
	domainCount := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || line == "payload:" {
			continue
		}
		if strings.HasPrefix(line, "-") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "-"))
		}
		line = unquoteRuleValue(stripInlineComment(line))
		if line == "" {
			continue
		}
		if strings.IndexByte(line, ',') >= 0 {
			hasComma = true
			break
		}
		if _, err := netip.ParsePrefix(line); err == nil {
			ipCount++
		} else if _, err := netip.ParseAddr(line); err == nil {
			ipCount++
		} else {
			domainCount++
		}
		if ipCount+domainCount >= 16 {
			break
		}
	}
	if hasComma {
		return FormatClashClassical
	}
	if ipCount > 0 && domainCount == 0 {
		return FormatClashIPCIDR
	}
	return FormatClashDomain
}
