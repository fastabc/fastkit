package spa

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

// ModuleBundleOptions configures dynamic ESM plugin bundle hosting.
type ModuleBundleOptions struct {
	AllowedModules func() map[string]fs.FS
	Precompressed  bool
	EnableETag     bool
	CacheControl   string      // defaults to "private, max-age=300"
	Limits         AssetLimits // bounds each selected dynamic asset
}

// NewModuleBundleHandler serves trusted module UI bundles keyed by the first
// path segment ("/<moduleID>/<assetPath>"). Never pass untrusted user uploads.
func NewModuleBundleHandler(opts ModuleBundleOptions) http.Handler {
	limits, limitErr := normalizeLimits(opts.Limits)
	cacheCtrl := opts.CacheControl
	if cacheCtrl == "" {
		cacheCtrl = "private, max-age=300"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if limitErr != nil {
			http.Error(w, "invalid module asset limits", http.StatusInternalServerError)
			return
		}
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
		if opts.Precompressed && servePrecompressed(w, r, bundle, assetPath, limits, assetMeta{}, false, opts.EnableETag, applyHeaders) {
			return
		}
		data, err := readAsset(bundle, assetPath, limits.MaxFileBytes)
		if errors.Is(err, fs.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, "invalid module asset", http.StatusInternalServerError)
			return
		}
		if !allowIdentity(w, r) {
			return
		}
		applyHeaders(w.Header())
		if opts.EnableETag {
			w.Header().Set("ETag", strongETag(data))
		}
		http.ServeContent(w, r, path.Base(assetPath), time.Time{}, bytes.NewReader(data))
	})
}
