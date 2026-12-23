package spa

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// ModuleBundleOptions configures dynamic ESM plugin bundle hosting.
type ModuleBundleOptions struct {
	AllowedModules func() map[string]fs.FS
	Precompressed  bool
	EnableETag     bool
	CacheControl   string // defaults to "private, max-age=300"
}

// NewModuleBundleHandler serves trusted module UI bundles keyed by the first
// path segment ("/<moduleID>/<assetPath>"). Never pass untrusted user uploads.
func NewModuleBundleHandler(opts ModuleBundleOptions) http.Handler {
	cacheCtrl := opts.CacheControl
	if cacheCtrl == "" {
		cacheCtrl = "private, max-age=300"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if opts.AllowedModules == nil {
			http.NotFound(w, r)
			return
		}
		raw := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		modID, assetPath, ok := strings.Cut(raw, "/")
		if !ok || modID == "" || assetPath == "" || !fs.ValidPath(assetPath) {
			http.NotFound(w, r)
			return
		}
		bundle := opts.AllowedModules()[modID]
		if bundle == nil {
			http.NotFound(w, r)
			return
		}

		applyHeaders := func(hdr http.Header) {
			hdr.Set("Content-Type", contentTypeForPath(assetPath))
			hdr.Set("X-Content-Type-Options", "nosniff")
			hdr.Set("Cross-Origin-Resource-Policy", "same-origin")
			hdr.Set("Cache-Control", cacheCtrl)
		}
		if opts.Precompressed {
			var etag string
			if opts.EnableETag {
				if gz, err := fs.ReadFile(bundle, assetPath+".gz"); err == nil {
					sum := sha256.Sum256(gz)
					etag = `"` + hex.EncodeToString(sum[:16]) + `"`
				}
			}
			if servePrecompressed(w, r, bundle, assetPath, etag, applyHeaders) {
				return
			}
		}
		info, err := fs.Stat(bundle, assetPath)
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		data, err := fs.ReadFile(bundle, assetPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		applyHeaders(w.Header())
		if opts.EnableETag {
			etag := strongETag(data)
			w.Header().Set("ETag", etag)
			if matchETag(r.Header.Get("If-None-Match"), etag) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
	})
}
