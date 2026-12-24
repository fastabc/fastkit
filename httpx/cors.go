package httpx

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

const defaultCORSMaxAge = 10 * time.Minute

// CORSConfig configures explicit fail-closed Cross-Origin Resource Sharing.
// Wildcard "*" is NEVER paired with AllowCredentials=true.
type CORSConfig struct {
	AllowedOrigins      []string
	AllowedMethods      []string
	AllowedHeaders      []string
	ExposedHeaders      []string
	AllowCredentials    bool
	AllowPrivateNetwork bool
	MaxAge              time.Duration
	DynamicPolicy       func(*http.Request) CORSConfig
	OnDenied            http.HandlerFunc
}

type compiledCORS struct {
	exact               map[string]struct{}
	allowWildcard       bool
	allowCredentials    bool
	allowPrivateNetwork bool
	methodsHeader       string
	headersHeader       string
	exposedHeader       string
	maxAgeHeader        string
	onDenied            http.HandlerFunc
}

func compileCORS(cfg CORSConfig) compiledCORS {
	exact := make(map[string]struct{}, len(cfg.AllowedOrigins))
	allowWildcard := false
	for _, raw := range cfg.AllowedOrigins {
		origin := strings.TrimSpace(raw)
		if origin == "" {
			continue
		}
		if origin == "*" {
			if !cfg.AllowCredentials {
				allowWildcard = true
			}
			continue
		}
		exact[origin] = struct{}{}
	}
	methods := cfg.AllowedMethods
	if len(methods) == 0 {
		methods = []string{
			http.MethodGet, http.MethodPost, http.MethodPut,
			http.MethodPatch, http.MethodDelete, http.MethodOptions,
		}
	}
	headers := cfg.AllowedHeaders
	if len(headers) == 0 {
		headers = []string{
			"Authorization", "Content-Type", "If-Match", "If-None-Match",
			"Last-Event-ID", "X-CSRF-Token", "X-Request-ID",
		}
	}
	maxAge := cfg.MaxAge
	if maxAge <= 0 {
		maxAge = defaultCORSMaxAge
	}
	return compiledCORS{
		exact:               exact,
		allowWildcard:       allowWildcard,
		allowCredentials:    cfg.AllowCredentials,
		allowPrivateNetwork: cfg.AllowPrivateNetwork,
		methodsHeader:       strings.Join(methods, ", "),
		headersHeader:       strings.Join(headers, ", "),
		exposedHeader:       strings.Join(cfg.ExposedHeaders, ", "),
		maxAgeHeader:        strconv.FormatInt(int64(maxAge/time.Second), 10),
		onDenied:            cfg.OnDenied,
	}
}

// WithCORS returns middleware enforcing an explicit CORS response policy.
// DynamicPolicy, when non-nil, is evaluated per request to support hot-reloaded
// origin lists. Disallowed preflights are rejected; ordinary requests still
// reach next without CORS permission headers. This is not a CSRF or general
// request authorization boundary.
func WithCORS(cfg CORSConfig) func(http.Handler) http.Handler {
	static := compileCORS(cfg)
	dynamic := cfg.DynamicPolicy
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pol := static
			if dynamic != nil {
				pol = compileCORS(dynamic(r))
			}
			origins := r.Header.Values("Origin")
			w.Header().Add("Vary", "Origin")
			if len(origins) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			requestedMethods := r.Header.Values("Access-Control-Request-Method")
			isPreflight := r.Method == http.MethodOptions && len(requestedMethods) > 0
			if isPreflight {
				w.Header().Add("Vary", "Access-Control-Request-Method")
				w.Header().Add("Vary", "Access-Control-Request-Headers")
				w.Header().Add("Vary", "Access-Control-Request-Private-Network")
			}
			deny := func() {
				if isPreflight {
					if pol.onDenied != nil {
						pol.onDenied(w, r)
						return
					}
					http.Error(w, "origin is not allowed", http.StatusForbidden)
					return
				}
				next.ServeHTTP(w, r)
			}
			// Origin is a single field, not a comma-separated list. Never grant
			// CORS from the first of conflicting field values, even under a
			// wildcard policy. Preserve explicitly configured opaque/custom
			// scheme origins; this check does not normalize their identity.
			if len(origins) != 1 || isPreflight && (len(requestedMethods) != 1 || !validSingleHeaderValue(strings.Trim(requestedMethods[0], " \t"))) {
				deny()
				return
			}
			origin := strings.Trim(origins[0], " \t")
			if !validSingleHeaderValue(origin) {
				deny()
				return
			}
			_, exactOK := pol.exact[origin]
			if !exactOK && !pol.allowWildcard {
				deny()
				return
			}

			if exactOK {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				if pol.allowCredentials {
					w.Header().Set("Access-Control-Allow-Credentials", "true")
				}
			} else {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			}

			if isPreflight {
				w.Header().Set("Access-Control-Allow-Methods", pol.methodsHeader)
				w.Header().Set("Access-Control-Allow-Headers", pol.headersHeader)
				w.Header().Set("Access-Control-Max-Age", pol.maxAgeHeader)
				privateNetwork := r.Header.Values("Access-Control-Request-Private-Network")
				if pol.allowPrivateNetwork && len(privateNetwork) == 1 && strings.EqualFold(strings.Trim(privateNetwork[0], " \t"), "true") {
					w.Header().Set("Access-Control-Allow-Private-Network", "true")
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if pol.exposedHeader != "" {
				w.Header().Set("Access-Control-Expose-Headers", pol.exposedHeader)
			}
			next.ServeHTTP(w, r)
		})
	}
}
