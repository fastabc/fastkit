package spa

import (
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"

	"github.com/fastabc/fastkit/netx/ssrf"
)

// DevProxyOptions configures a loopback-only development reverse proxy (e.g. Vite).
type DevProxyOptions struct {
	TargetURL string
	BasePath  string
}

// NewDevLoopbackProxy constructs a reverse proxy strictly restricted to
// loopback targets (localhost, 127.0.0.1, ::1) with environment proxies disabled
// and DNS-rebinding-safe loopback dialing. Non-loopback targets fail at
// construction time.
func NewDevLoopbackProxy(opts DevProxyOptions) (http.Handler, error) {
	raw := strings.TrimSpace(opts.TargetURL)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, fmt.Errorf("spa: invalid dev proxy target %q", opts.TargetURL)
	}
	host := strings.ToLower(u.Hostname())
	isLoopback := ssrf.IsExplicitLoopbackHost(host)
	if !isLoopback {
		if addr, err := netip.ParseAddr(host); err == nil && addr.Zone() == "" && addr.IsLoopback() {
			isLoopback = true
		}
	}
	if !isLoopback {
		return nil, fmt.Errorf("spa: dev proxy target host %q must be loopback", u.Hostname())
	}

	proxy := httputil.NewSingleHostReverseProxy(u)
	proxy.Transport = ssrf.NewTransport(ssrf.Policy{
		AllowLoopback:  true,
		AllowPlainHTTP: true,
	})
	basePath := normalizeBasePath(opts.BasePath)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if basePath != "/" && !strings.HasPrefix(r.URL.Path, basePath) {
			http.NotFound(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}), nil
}
