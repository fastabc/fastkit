package httpx

import (
	"net/http"
	"strings"
)

// ExtractBearerHeader parses a Bearer token from a raw Authorization header value.
func ExtractBearerHeader(raw string) string {
	authz := strings.TrimSpace(raw)
	scheme, token, ok := strings.Cut(authz, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return ""
	}
	return token
}

// ExtractBearerToken parses a Bearer token from r's Authorization header.
func ExtractBearerToken(r *http.Request) string {
	if r == nil {
		return ""
	}
	return ExtractBearerHeader(r.Header.Get("Authorization"))
}
