package spa

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
)

func strongETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// Mirror the entity-tag portion of ServeContent's RFC 9110 preconditions
// for streamed identity responses and the rewritten index (no modtime).
// If-Match precedes If-None-Match; weak tags only participate in the latter.
func checkTagPreconditions(w http.ResponseWriter, r *http.Request) bool {
	h := w.Header()
	tag := h.Get("ETag")
	if v := r.Header.Get("If-Match"); v != "" && !matchETag(v, tag, false) {
		w.WriteHeader(http.StatusPreconditionFailed)
		return true
	}
	if matchETag(r.Header.Get("If-None-Match"), tag, true) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusPreconditionFailed)
			return true
		}
		h.Del("Content-Type")
		h.Del("Content-Length")
		h.Del("Content-Encoding")
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	return false
}

func matchETag(values, tag string, weak bool) bool {
	for values != "" {
		values = strings.TrimSpace(values)
		if values == "" {
			break
		}
		if values[0] == ',' {
			values = values[1:]
			continue
		}
		if values[0] == '*' {
			return true
		}
		// The opaque quoted tag can contain commas; do not split it into
		// independent tokens or recognize wildcard/valid tags inside it.
		opaque := strings.TrimPrefix(values, "W/")
		if len(opaque) < 2 || opaque[0] != '"' {
			break
		}
		end := 1
		for ; end < len(opaque) && opaque[end] != '"'; end++ {
			c := opaque[end]
			if c != 0x21 && (c < 0x23 || c == 0x7f) {
				return false
			}
		}
		if end == len(opaque) {
			break
		}
		candidate := values[:len(values)-len(opaque)+end+1]
		if weak && strings.TrimPrefix(candidate, "W/") == strings.TrimPrefix(tag, "W/") ||
			!weak && candidate == tag && candidate[0] == '"' {
			return true
		}
		values = opaque[end+1:]
	}
	return false
}
