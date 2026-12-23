package ruleset

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"
)

func parseClashLines(data []byte, format Format, opts ParseOptions) (*RuleSet, *ParseReport, error) {
	rs := &RuleSet{}
	rep := &ParseReport{Format: format}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	lineNo := 0
	inPayload := false
	for sc.Scan() {
		lineNo++
		raw := strings.TrimSpace(sc.Text())
		if raw == "" || strings.HasPrefix(raw, "#") {
			continue
		}
		if raw == "payload:" {
			inPayload = true
			continue
		}
		if strings.HasPrefix(raw, "-") {
			raw = strings.TrimSpace(strings.TrimPrefix(raw, "-"))
		} else if inPayload && strings.Contains(raw, ":") && !strings.Contains(raw, "/") && !strings.Contains(raw, ",") {
			// Another top-level YAML key ended payload:.
			inPayload = false
			continue
		}
		raw = stripInlineComment(raw)
		raw = unquoteRuleValue(raw)
		if raw == "" {
			continue
		}

		switch format {
		case FormatClashDomain:
			if err := addClashDomainEntry(rs, raw); err != nil {
				if opts.Strict {
					return nil, nil, fmt.Errorf("ruleset: line %d: %w", lineNo, err)
				}
				rep.Skipped = append(rep.Skipped, SkippedRule{Line: lineNo, Raw: raw, Reason: err.Error()})
				continue
			}
			rep.Added++

		case FormatClashIPCIDR:
			if err := rs.AddIPCIDR(raw); err != nil {
				if opts.Strict {
					return nil, nil, fmt.Errorf("ruleset: line %d: %w", lineNo, err)
				}
				rep.Skipped = append(rep.Skipped, SkippedRule{Line: lineNo, Raw: raw, Reason: err.Error()})
				continue
			}
			rep.Added++

		case FormatClashClassical:
			added, reason, err := addClashClassicalEntry(rs, raw, opts)
			if err != nil {
				if opts.Strict {
					return nil, nil, fmt.Errorf("ruleset: line %d: %w", lineNo, err)
				}
				rep.Skipped = append(rep.Skipped, SkippedRule{Line: lineNo, Raw: raw, Reason: reason})
				continue
			}
			if added {
				rep.Added++
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, nil, fmt.Errorf("ruleset: scan clash rules: %w", err)
	}
	return rs, rep, nil
}

func addClashDomainEntry(rs *RuleSet, entry string) error {
	switch {
	case strings.HasPrefix(entry, "+."):
		if !rs.AddHostSuffixInclusive(entry[2:]) {
			return fmt.Errorf("invalid inclusive domain %q", entry)
		}
		return nil
	case strings.HasPrefix(entry, "*."):
		if !rs.AddHostSubdomain(entry[2:]) {
			return fmt.Errorf("invalid wildcard domain %q", entry)
		}
		return nil
	case strings.HasPrefix(entry, "."):
		if !rs.AddHostSubdomain(entry[1:]) {
			return fmt.Errorf("invalid subdomain %q", entry)
		}
		return nil
	default:
		if !rs.AddHostExact(entry) {
			return fmt.Errorf("invalid exact domain %q", entry)
		}
		return nil
	}
}

func addClashClassicalEntry(rs *RuleSet, line string, opts ParseOptions) (bool, string, error) {
	parts := strings.Split(line, ",")
	if len(parts) < 2 {
		// Fallback: allow bare domain or CIDR lines inside mixed .list files.
		if err := rs.AddIPCIDR(line); err == nil {
			return true, "", nil
		}
		if err := addClashDomainEntry(rs, line); err == nil {
			return true, "", nil
		}
		msg := fmt.Sprintf("unrecognized classical entry %q", line)
		return false, msg, fmt.Errorf("%s", msg)
	}
	kind := strings.ToUpper(strings.TrimSpace(parts[0]))
	val := strings.TrimSpace(parts[1])
	switch kind {
	case "DOMAIN":
		if !rs.AddHostExact(val) {
			msg := fmt.Sprintf("invalid DOMAIN %q", val)
			return false, msg, fmt.Errorf("%s", msg)
		}
		return true, "", nil
	case "DOMAIN-SUFFIX":
		if strings.HasPrefix(val, ".") {
			if !rs.AddHostSubdomain(val[1:]) {
				msg := fmt.Sprintf("invalid DOMAIN-SUFFIX %q", val)
				return false, msg, fmt.Errorf("%s", msg)
			}
			return true, "", nil
		}
		if !rs.AddHostSuffixInclusive(val) {
			msg := fmt.Sprintf("invalid DOMAIN-SUFFIX %q", val)
			return false, msg, fmt.Errorf("%s", msg)
		}
		return true, "", nil
	case "DOMAIN-KEYWORD":
		if !opts.AllowKeywords {
			msg := "DOMAIN-KEYWORD disabled by ParseOptions"
			return false, msg, fmt.Errorf("%s", msg)
		}
		if len(rs.HostKeywords) >= opts.maxKeywords() {
			msg := fmt.Sprintf("DOMAIN-KEYWORD limit (%d) exceeded", opts.maxKeywords())
			return false, msg, fmt.Errorf("%s", msg)
		}
		if !rs.AddHostKeyword(val) {
			msg := fmt.Sprintf("invalid DOMAIN-KEYWORD %q", val)
			return false, msg, fmt.Errorf("%s", msg)
		}
		return true, "", nil
	case "IP-CIDR", "IP-CIDR6":
		if err := rs.AddIPCIDR(val); err != nil {
			return false, err.Error(), err
		}
		return true, "", nil
	case "SRC-IP-CIDR":
		msg := "unsupported directional clash rule SRC-IP-CIDR"
		return false, msg, fmt.Errorf("%s", msg)
	default:
		msg := fmt.Sprintf("unsupported clash rule type %q", kind)
		return false, msg, fmt.Errorf("%s", msg)
	}
}

func stripInlineComment(s string) string {
	inSingle := false
	inDouble := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#':
			if !inSingle && !inDouble {
				return strings.TrimSpace(s[:i])
			}
		}
	}
	return strings.TrimSpace(s)
}

func unquoteRuleValue(s string) string {
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			return strings.TrimSpace(s[1 : len(s)-1])
		}
	}
	return s
}
