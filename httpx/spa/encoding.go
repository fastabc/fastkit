package spa

import (
	"net/http"
	"strings"
)

func allowIdentity(w http.ResponseWriter, r *http.Request) bool {
	_, ok := chooseEncoding(r, false)
	return varyEncoding(w, ok)
}

func varyEncoding(w http.ResponseWriter, acceptable bool) bool {
	w.Header().Add("Vary", "Accept-Encoding")
	if !acceptable {
		// Do not commit headers, a body or an ETag for a prohibited representation.
		w.WriteHeader(http.StatusNotAcceptable)
	}
	return acceptable
}

// A positive gzip preference is preferred over implicit identity, as for
// ordinary browsers. Explicit qualities rank the actual representations.
// Equal qualities prefer compressed bytes. An explicit token overrides "*";
// repeated tokens use the least permissive quality independent of order.
func chooseEncoding(r *http.Request, availableGzip bool) (gzip, acceptable bool) {
	g, i, star := -1, -1, -1
	for _, h := range r.Header.Values("Accept-Encoding") {
		for entry := range strings.SplitSeq(h, ",") {
			name, params, _ := strings.Cut(strings.TrimSpace(entry), ";")
			var dst *int
			switch {
			case strings.EqualFold(strings.TrimSpace(name), "gzip"):
				dst = &g
			case strings.EqualFold(strings.TrimSpace(name), "identity"):
				dst = &i
			case strings.TrimSpace(name) == "*":
				dst = &star
			default:
				continue
			}
			q := encodingQuality(params)
			if *dst < 0 || q < *dst {
				*dst = q
			}
		}
	}
	if g < 0 {
		g = star
	}
	if availableGzip && g > 0 && g >= i {
		return true, true
	}
	return false, i > 0 || i < 0 && star != 0
}

// Parse RFC 9110 qvalues in thousandths. Treat malformed or duplicate
// weights as zero rather than accidentally widening acceptance.
func encodingQuality(params string) int {
	q := 1000
	seen := false
	for p := range strings.SplitSeq(params, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		if seen || !ok {
			return 0
		}
		seen = true
		v = strings.TrimSpace(v)
		if len(v) == 0 || len(v) > 5 || (v[0] != '0' && v[0] != '1') {
			return 0
		}
		q = int(v[0]-'0') * 1000
		if len(v) > 1 {
			if v[1] != '.' {
				return 0
			}
			factor := 100
			for _, d := range v[2:] {
				if d < '0' || d > '9' || v[0] == '1' && d != '0' {
					return 0
				}
				q += int(d-'0') * factor
				factor /= 10
			}
		}
	}
	return q
}
