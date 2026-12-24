package httpx

import (
	"errors"
	"strings"

	"github.com/fastabc/fastkit/netx"
)

// ErrInvalidOrigin denotes an input that is not one unambiguous HTTP(S) origin.
var ErrInvalidOrigin = errors.New("httpx: invalid HTTP origin")

// OriginOptions restricts literal HTTP(S) origin syntax. The default accepts
// HTTP and HTTPS and normalizes scheme and authority spelling. HTTPSOnly
// requires HTTPS. The Authority options control normalization; DefaultPort
// must be zero because the origin scheme determines the port, and
// AllowBareIPv6 must be false because URI literals require brackets.
// Authority.RequireCanonical also requires the complete origin to be canonical.
type OriginOptions struct {
	HTTPSOnly bool
	Authority netx.AuthorityOptions
}

// Origin is a parsed HTTP(S) scheme and authority. Canonical omits the default
// scheme port and contains no path. The original explicit-port information
// remains in Authority. It is not proof that a browser, client or proxy is
// trusted to act for that origin.
type Origin struct {
	Scheme    string
	Authority netx.Authority
	Canonical string
}

// ParseOrigin parses an exact HTTP(S) tuple origin. Unlike a general URL
// parser, it rejects every path (even "/"), userinfo, query, fragment,
// escaping, multiple origins, opaque "null" and wildcards. Callers compare
// the canonical value with their explicit policy. It does not inspect request
// headers, authorize CORS/CSRF or infer a scheme from a reverse proxy.
func ParseOrigin(raw string, opts OriginOptions) (Origin, error) {
	if len(raw) > 268 {
		return Origin{}, ErrInvalidOrigin
	}
	scheme, authority, ok := strings.Cut(raw, "://")
	if !ok || opts.Authority.DefaultPort != 0 || opts.Authority.AllowBareIPv6 {
		return Origin{}, ErrInvalidOrigin
	}
	// RFC schemes are ASCII; Unicode case-folding would admit "httpſ".
	for i := 0; i < len(scheme); i++ {
		if scheme[i] > 127 {
			return Origin{}, ErrInvalidOrigin
		}
	}
	scheme = strings.ToLower(scheme)
	switch {
	case scheme == "https":
		opts.Authority.DefaultPort = 443
	case !opts.HTTPSOnly && scheme == "http":
		opts.Authority.DefaultPort = 80
	default:
		return Origin{}, ErrInvalidOrigin
	}

	a, err := netx.ParseAuthority(authority, opts.Authority)
	if err != nil {
		return Origin{}, ErrInvalidOrigin
	}
	canonical := scheme + "://" + a.Canonical
	if opts.Authority.RequireCanonical && raw != canonical {
		return Origin{}, ErrInvalidOrigin
	}
	return Origin{Scheme: scheme, Authority: a, Canonical: canonical}, nil
}
