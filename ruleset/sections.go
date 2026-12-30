package ruleset

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"
)

// clashLines accepts a flat .list, a flat YAML sequence, or the block sequence
// of a top-level payload key. It is intentionally not a general YAML parser.
// Detection and parsing must see exactly the same candidate rule entries.
func clashLines(data []byte, visit func(line int, value, problem string) error) error {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	root, itemIndent := -1, -1
	section := "bare"
	payloadSeen := false
	documentStarted, documentEnded := false, false
	for line := 1; sc.Scan(); line++ {
		original := sc.Text()
		if line == 1 {
			original = strings.TrimPrefix(original, "\uFEFF")
		}
		s := stripInlineComment(strings.TrimSpace(original))
		if s == "" {
			continue
		}
		indent := len(original) - len(strings.TrimLeft(original, " \t"))
		// Document indicators are YAML syntax only in column zero. A ruleset
		// is a single document; never import rules from an adjacent document.
		if documentEnded || indent == 0 && s == "---" && documentStarted {
			return visit(line, s, "multiple Clash documents are unsupported")
		}
		if indent == 0 && (s == "---" || s == "...") {
			documentStarted = true
			documentEnded = s == "..."
			continue
		}
		documentStarted = true
		if root < 0 || indent < root {
			root = indent
		}
		item := s == "-" || strings.HasPrefix(s, "- ") || strings.HasPrefix(s, "-\t")
		if !item && indent == root {
			key, inline, ok := clashKey(s)
			if ok {
				itemIndent = -1
				section = "skip"
				if key == "payload" && !payloadSeen && (inline == "" || inline == "[]") {
					payloadSeen = true
					if inline == "" {
						section = "payload"
					}
					continue
				}
				if err := visit(line, s, "unsupported or duplicate Clash section"); err != nil {
					return err
				}
				continue
			}
		}
		if section == "skip" {
			continue
		}
		if section == "payload" && !item {
			if err := visit(line, s, "expected a flat payload sequence item"); err != nil {
				return err
			}
			// A nested map must not donate its entries to this payload. Resume
			// at the original item indentation, or the next top-level mapping.
			if itemIndent < 0 || indent <= itemIndent {
				section = "skip"
			}
			continue
		}
		if itemIndent < 0 {
			itemIndent = indent
		}
		if indent != itemIndent && (section != "bare" || item) {
			if err := visit(line, s, "unexpected nesting in flat Clash list"); err != nil {
				return err
			}
			continue
		}
		if item {
			s = strings.TrimSpace(s[1:])
		}
		if _, _, ok := clashKey(s); ok || s == "" || s[0] == '[' || s[0] == '{' {
			if err := visit(line, s, "expected a scalar Clash rule"); err != nil {
				return err
			}
			continue
		}
		if err := visit(line, unquoteRuleValue(s), ""); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("ruleset: scan clash rules: %w", err)
	}
	return nil
}

// A mapping separator is followed by whitespace or end-of-line, unlike
// the address colons that occur in IPv6 CIDRs, including a trailing "::".
func clashKey(s string) (key, value string, ok bool) {
	k, tail, found := strings.Cut(s, ":")
	if !found || k == "" || (tail != "" && tail[0] != ' ' && tail[0] != '\t') {
		return "", "", false
	}
	return unquoteRuleValue(strings.TrimSpace(k)), strings.TrimSpace(tail), true
}
