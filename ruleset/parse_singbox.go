package ruleset

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fastabc/fastkit/jsonx"
)

type singBoxDocument struct {
	Version int               `json:"version"`
	Rules   []json.RawMessage `json:"rules"`
}

type singBoxRule struct {
	Type          string   `json:"type,omitempty"`
	Mode          string   `json:"mode,omitempty"`
	Invert        bool     `json:"invert,omitempty"`
	Domain        []string `json:"domain,omitempty"`
	DomainSuffix  []string `json:"domain_suffix,omitempty"`
	DomainKeyword []string `json:"domain_keyword,omitempty"`
	DomainRegex   []string `json:"domain_regex,omitempty"`
	IPCIDR        []string `json:"ip_cidr,omitempty"`
	SourceIPCIDR  []string `json:"source_ip_cidr,omitempty"`
	Rules         []any    `json:"rules,omitempty"`
}

func decodeStrictJSON(data []byte, dst any) error {
	// Use the same structural decoder as the other policy/config surfaces:
	// duplicate typed field names and null rule objects cannot silently shadow
	// previously parsed rules.
	return jsonx.DecodeBytes(data, int64(len(data)), dst, jsonx.Options{
		RequireObject: true, RejectNull: true, DuplicateKeys: jsonx.StructFold, DisallowUnknownFields: true,
	})
}

func parseSingBoxJSON(data []byte, opts ParseOptions) (*RuleSet, *ParseReport, error) {
	var doc singBoxDocument
	if err := decodeStrictJSON(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("ruleset: decode sing-box json: %w", err)
	}
	if doc.Version < 1 || doc.Version > 3 {
		return nil, nil, fmt.Errorf("ruleset: unsupported sing-box rule-set version %d", doc.Version)
	}

	rs := &RuleSet{}
	rep := &ParseReport{Format: FormatSingBox}

	skipOrErr := func(idx int, raw, msg string) error {
		if opts.Strict {
			return fmt.Errorf("ruleset: %s", msg)
		}
		rep.Skipped = append(rep.Skipped, SkippedRule{Line: idx + 1, Raw: raw, Reason: msg})
		return nil
	}

	for idx, rawRule := range doc.Rules {
		var r singBoxRule
		if err := decodeStrictJSON(rawRule, &r); err != nil {
			msg := fmt.Sprintf("unsupported or unknown sing-box rule fields at rules[%d]: %v", idx, err)
			if err := skipOrErr(idx, "unknown_field", msg); err != nil {
				return nil, nil, err
			}
			continue
		}
		if r.Type != "" || r.Mode != "" || len(r.Rules) > 0 {
			msg := fmt.Sprintf("unsupported sing-box logical rule at rules[%d]", idx)
			if err := skipOrErr(idx, "logical", msg); err != nil {
				return nil, nil, err
			}
			continue
		}
		if r.Invert {
			msg := fmt.Sprintf("unsupported sing-box invert rule at rules[%d]", idx)
			if err := skipOrErr(idx, "invert", msg); err != nil {
				return nil, nil, err
			}
			continue
		}
		if len(r.DomainRegex) > 0 {
			msg := fmt.Sprintf("unsupported sing-box domain_regex at rules[%d]", idx)
			if err := skipOrErr(idx, "domain_regex", msg); err != nil {
				return nil, nil, err
			}
			continue
		}
		// Never conflate source_ip_cidr with destination ip_cidr: reject or skip the whole rule.
		if len(r.SourceIPCIDR) > 0 {
			msg := fmt.Sprintf("unsupported directional sing-box source_ip_cidr at rules[%d]", idx)
			if err := skipOrErr(idx, "source_ip_cidr", msg); err != nil {
				return nil, nil, err
			}
			continue
		}
		if !opts.AllowKeywords && len(r.DomainKeyword) > 0 {
			msg := fmt.Sprintf("sing-box domain_keyword disabled by ParseOptions at rules[%d]", idx)
			if err := skipOrErr(idx, "domain_keyword", msg); err != nil {
				return nil, nil, err
			}
			continue
		}
		// Stage appends on a copy of the slice headers. Publish lengths and
		// counts together only once every entry in the rule has passed.
		next := *rs
		if err := addSingBoxEntries(&next, r, opts); err != nil {
			if err := skipOrErr(idx, string(rawRule), fmt.Sprintf("rules[%d]: %v", idx, err)); err != nil {
				return nil, nil, err
			}
			continue
		}
		*rs = next
		rep.Added += len(r.Domain) + len(r.DomainSuffix) + len(r.DomainKeyword) + len(r.IPCIDR)
	}
	return rs, rep, nil
}

func addSingBoxEntries(rs *RuleSet, r singBoxRule, opts ParseOptions) error {
	for _, d := range r.Domain {
		if !rs.AddHostExact(d) {
			return fmt.Errorf("invalid sing-box domain %q", d)
		}
	}
	for _, sfx := range r.DomainSuffix {
		raw := strings.TrimSpace(sfx)
		var ok bool
		if strings.HasPrefix(raw, ".") {
			ok = rs.AddHostSubdomain(raw[1:])
		} else {
			ok = rs.AddHostSuffixInclusive(raw)
		}
		if !ok {
			return fmt.Errorf("invalid sing-box domain_suffix %q", sfx)
		}
	}
	for _, kw := range r.DomainKeyword {
		if len(rs.HostKeywords) >= opts.maxKeywords() {
			return fmt.Errorf("domain_keyword limit (%d) exceeded", opts.maxKeywords())
		}
		if !rs.AddHostKeyword(kw) {
			return fmt.Errorf("invalid sing-box domain_keyword %q", kw)
		}
	}
	for _, cidr := range r.IPCIDR {
		if err := rs.AddIPCIDR(cidr); err != nil {
			return err
		}
	}
	return nil
}
