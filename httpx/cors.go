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
		maxAgeHeader:        strconv.Itoa(int(maxAge / time.Second)),
		onDenied:            cfg.OnDenied,
	}
}

// WithCORS returns middleware enforcing an explicit CORS policy. DynamicPolicy,
// when non-nil, is evaluated per request to support hot-reloaded origin lists.
func WithCORS(cfg CORSConfig) func(http.Handler) http.Handler {
	static := compileCORS(cfg)
	dynamic := cfg.DynamicPolicy
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pol := static
			if dynamic != nil {
				pol = compileCORS(dynamic(r))
			}
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			w.Header().Add("Vary", "Origin")
			if origin == "" {
				next.ServeHTTP(w, r)
				return
			}
			isPreflight := r.Method == http.MethodOptions &&
				strings.TrimSpace(r.Header.Get("Access-Control-Request-Method")) != ""
			if isPreflight {
				w.Header().Add("Vary", "Access-Control-Request-Method")
				w.Header().Add("Vary", "Access-Control-Request-Headers")
			}

			_, exactOK := pol.exact[origin]
			if !exactOK && !pol.allowWildcard {
				if isPreflight {
					if pol.onDenied != nil {
						pol.onDenied(w, r)
						return
					}
					http.Error(w, "origin is not allowed", http.StatusForbidden)
					return
				}
				next.ServeHTTP(w, r)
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
				if pol.allowPrivateNetwork && strings.EqualFold(strings.TrimSpace(r.Header.Get("Access-Control-Request-Private-Network")), "true") {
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
