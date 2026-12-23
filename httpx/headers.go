package httpx

import (
	"fmt"
	"net/http"
	"time"
)

const defaultSecurityCSP = "default-src 'self'; frame-ancestors 'none'; base-uri 'self'; object-src 'none'"

// SecurityHeadersConfig customizes HTTP defense-in-depth response headers.
type SecurityHeadersConfig struct {
	ContentSecurityPolicy string
	FrameOptions          string
	ReferrerPolicy        string
	CacheControl          string
	EnableHSTS            bool
	HSTSMaxAge            time.Duration
}

// DefaultSecurityHeadersConfig returns strict defaults suitable for API responses.
func DefaultSecurityHeadersConfig() SecurityHeadersConfig {
	return SecurityHeadersConfig{
		ContentSecurityPolicy: defaultSecurityCSP,
		FrameOptions:          "DENY",
		ReferrerPolicy:        "no-referrer",
		CacheControl:          "no-store",
		EnableHSTS:            true,
		HSTSMaxAge:            365 * 24 * time.Hour,
	}
}

// WithSecurityHeaders attaches defense-in-depth headers before invoking next.
func WithSecurityHeaders(cfg SecurityHeadersConfig) func(http.Handler) http.Handler {
	csp := cfg.ContentSecurityPolicy
	if csp == "" {
		csp = defaultSecurityCSP
	}
	frameOptions := cfg.FrameOptions
	if frameOptions == "" {
		frameOptions = "DENY"
	}
	referrer := cfg.ReferrerPolicy
	if referrer == "" {
		referrer = "no-referrer"
	}
	cacheControl := cfg.CacheControl
	if cacheControl == "" {
		cacheControl = "no-store"
	}
	hstsSeconds := int64(cfg.HSTSMaxAge / time.Second)
	if cfg.EnableHSTS && hstsSeconds <= 0 {
		hstsSeconds = int64((365 * 24 * time.Hour) / time.Second)
	}
	hstsValue := fmt.Sprintf("max-age=%d; includeSubDomains", hstsSeconds)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("X-Frame-Options", frameOptions)
			h.Set("Referrer-Policy", referrer)
			h.Set("Content-Security-Policy", csp)
			h.Set("Cache-Control", cacheControl)
			if cfg.EnableHSTS && r.TLS != nil {
				h.Set("Strict-Transport-Security", hstsValue)
			}
			next.ServeHTTP(w, r)
		})
	}
}
