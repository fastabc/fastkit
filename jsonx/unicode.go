package jsonx

import (
	"strings"
	"unicode"
)

// foldKey uses the least rune of a Unicode simple-fold cycle, the same
// equivalence relation used for encoding/json's case-insensitive field match.
// ToLower is not equivalent: e.g. S, s, and LONG S (U+017F) share a cycle.
func foldKey(key string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, key)
}

// validSurrogates rejects unpaired UTF-16 escapes in JSON string literals.
// JSON syntax itself is checked by encoding/json; malformed escape syntax
// here is left for that decoder rather than treated as a valid document.
func validSurrogates(data []byte) bool {
	inString := false
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '"':
			inString = !inString
		case '\\':
			if !inString || i+1 >= len(data) {
				continue
			}
			i++ // the immediately following byte is escaped
			if data[i] != 'u' || i+4 >= len(data) {
				continue
			}
			n, ok := hex4(data[i+1 : i+5])
			if !ok {
				continue
			}
			i += 4
			if n >= 0xdc00 && n <= 0xdfff { // low surrogate without a high surrogate
				return false
			}
			if n < 0xd800 || n > 0xdbff {
				continue
			}
			if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
				return false
			}
			low, ok := hex4(data[i+3 : i+7])
			if !ok || low < 0xdc00 || low > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

func hex4(s []byte) (uint16, bool) {
	var n uint16
	for _, c := range s {
		n <<= 4
		switch {
		case c >= '0' && c <= '9':
			n |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			n |= uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			n |= uint16(c-'A') + 10
		default:
			return 0, false
		}
	}
	return n, true
}
