package httpx

import (
	"net/http"
	"strings"
)

// ExtractBearerHeader parses one opaque Bearer token from an Authorization
// field value. It rejects control/non-ASCII bytes and comma-combined values.
// This is extraction, not token authentication.
func ExtractBearerHeader(raw string) string {
	authz := strings.Trim(raw, " \t")
	scheme, token, ok := strings.Cut(authz, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	token = strings.Trim(token, " \t")
	if !validSingleHeaderValue(token) {
		return ""
	}
	return token
}

// ExtractBearerToken parses a single Authorization field. Absent, malformed,
// or repeated credentials produce an empty string. Hosts that support other
// credential types must enforce their own policy for malformed/present headers
// before falling back to an alternative identity.
func ExtractBearerToken(r *http.Request) string {
	if r == nil {
		return ""
	}
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	return ExtractBearerHeader(values[0])
}

// validSingleHeaderValue excludes control bytes, whitespace, non-ASCII and
// comma-combined field values without imposing an application token format.
func validSingleHeaderValue(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e || s[i] == ',' {
			return false
		}
	}
	return true
}
