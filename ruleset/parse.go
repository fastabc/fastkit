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
		return parseCanonicalJSON(data, opts)
	case FormatSingBox:
		return parseSingBoxJSON(data, opts)
	case FormatClashDomain, FormatClashIPCIDR, FormatClashClassical:
		return parseClashLines(data, format, opts)
	default:
		return nil, nil, fmt.Errorf("ruleset: unknown format %q", format)
	}
}

func parseCanonicalJSON(data []byte, opts ParseOptions) (*RuleSet, *ParseReport, error) {
	var raw struct {
		Name          string   `json:"name,omitempty"`
		HostExact     []string `json:"host_exact,omitempty"`
		HostSubdomain []string `json:"host_subdomain,omitempty"`
		HostKeywords  []string `json:"host_keywords,omitempty"`
		IPCIDRs       []string `json:"ip_cidrs,omitempty"`
	}
	if err := decodeStrictJSON(data, &raw); err != nil {
		return nil, nil, fmt.Errorf("ruleset: decode canonical json: %w", err)
	}
	rs := &RuleSet{Name: raw.Name}
	rep := &ParseReport{Format: FormatCanonicalJSON}
	for _, field := range []struct {
		name   string
		values []string
		add    func(string) bool
	}{
		{"host_exact", raw.HostExact, rs.AddHostExact},
		{"host_subdomain", raw.HostSubdomain, rs.AddHostSubdomain},
		{"host_keywords", raw.HostKeywords, rs.AddHostKeyword},
	} {
		for i, value := range field.values {
			var reason string
			switch {
			case field.name == "host_keywords" && !opts.AllowKeywords:
				reason = "keywords disabled"
			case field.name == "host_keywords" && len(rs.HostKeywords) >= opts.maxKeywords():
				reason = fmt.Sprintf("keyword limit (%d) exceeded", opts.maxKeywords())
			case !field.add(value):
				reason = "invalid entry"
			default:
				rep.Added++
				continue
			}
			msg := fmt.Sprintf("%s[%d]: %s", field.name, i, reason)
			if opts.Strict {
				return nil, nil, fmt.Errorf("ruleset: %s", msg)
			}
			rep.Skipped = append(rep.Skipped, SkippedRule{Raw: value, Reason: msg})
		}
	}
	for i, c := range raw.IPCIDRs {
		if err := rs.AddIPCIDR(c); err != nil {
			msg := fmt.Sprintf("ip_cidrs[%d]: %v", i, err)
			if opts.Strict {
				return nil, nil, fmt.Errorf("ruleset: %s", msg)
			}
			rep.Skipped = append(rep.Skipped, SkippedRule{Raw: c, Reason: msg})
			continue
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
		}
		// Malformed objects must reach a JSON decoder, never a line parser.
		return FormatCanonicalJSON
	}

	sc := bufio.NewScanner(bytes.NewReader(trimmed))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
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
			return FormatClashClassical
		}
		if _, err := netip.ParsePrefix(line); err == nil {
			ipCount++
		} else if _, err := netip.ParseAddr(line); err == nil {
			ipCount++
		} else {
			domainCount++
		}
		if ipCount > 0 && domainCount > 0 {
			return FormatClashClassical
		}
	}
	if ipCount > 0 {
		return FormatClashIPCIDR
	}
	return FormatClashDomain
}
