package spa

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
)

const (
	defaultSPACSP    = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; object-src 'none'"
	defaultMaxCached = 128
)

var defaultStaticExts = []string{
	".js", ".mjs", ".css", ".map", ".wasm", ".json",
	".svg", ".png", ".jpg", ".jpeg", ".webp", ".avif", ".gif", ".ico",
	".woff", ".woff2", ".ttf", ".eot", ".txt",
}

// Options configures a zero-business-logic embedded SPA and static asset host.
type Options struct {
	BasePath      string
	APIPrefixes   []string
	ImmutableDirs []string // defaults to ["assets/"]
	StaticExts    []string // defaults to common web asset extensions
	SharedFS      fs.FS    // optional shared chunk overlay (e.g. FastDash Studio+Portal)
	CSP           string   // defaults to strict same-origin CSP
	Precompressed bool     // serve *.gz with transparent gunzip fallback
	EnableETag    bool     // precompute SHA-256 ETags and answer If-None-Match (304)
	MaxIndexCache int      // defaults to 128 when IndexCacheKey is provided
	IndexRewriter func(r *http.Request, raw []byte) []byte
	IndexCacheKey func(r *http.Request) string
}

type handler struct {
	dist          fs.FS
	shared        fs.FS
	basePath      string
	apiPrefixes   []string
	immutableDirs []string
	staticExts    map[string]struct{}
	csp           string
	precompressed bool
	enableETag    bool
	maxCache      int
	rewriter      func(*http.Request, []byte) []byte
	cacheKey      func(*http.Request) string

	rawIndex []byte
	etags    map[string]string
	mu       sync.Mutex
	indexes  map[string]cachedIndex
}

type cachedIndex struct {
	body []byte
	etag string
}

// NewHandler constructs an http.Handler serving dist (with optional SharedFS fallback).
func NewHandler(dist fs.FS, opts Options) (http.Handler, error) {
	if dist == nil {
		return nil, errors.New("spa: dist fs.FS is required")
	}
	basePath := normalizeBasePath(opts.BasePath)
	apiPrefixes := make([]string, 0, len(opts.APIPrefixes))
	for _, p := range opts.APIPrefixes {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		apiPrefixes = append(apiPrefixes, strings.TrimSuffix(p, "/"))
	}
	immDirs := opts.ImmutableDirs
	if len(immDirs) == 0 {
		immDirs = []string{"assets/"}
	} else {
		immDirs = slices.Clone(immDirs)
	}
	for i, d := range immDirs {
		d = strings.TrimPrefix(path.Clean("/"+d), "/")
		if d != "" && !strings.HasSuffix(d, "/") {
			d += "/"
		}
		immDirs[i] = d
	}

	exts := opts.StaticExts
	if len(exts) == 0 {
		exts = defaultStaticExts
	}
	extSet := make(map[string]struct{}, len(exts))
	for _, e := range exts {
		e = strings.ToLower(strings.TrimSpace(e))
		if e != "" {
			if !strings.HasPrefix(e, ".") {
				e = "." + e
			}
			extSet[e] = struct{}{}
		}
	}

	csp := opts.CSP
	if csp == "" {
		csp = defaultSPACSP
	}
	maxCache := opts.MaxIndexCache
	if maxCache <= 0 {
		maxCache = defaultMaxCached
	}

	h := &handler{
		dist:          dist,
		shared:        opts.SharedFS,
		basePath:      basePath,
		apiPrefixes:   apiPrefixes,
		immutableDirs: immDirs,
		staticExts:    extSet,
		csp:           csp,
		precompressed: opts.Precompressed,
		enableETag:    opts.EnableETag,
		maxCache:      maxCache,
		rewriter:      opts.IndexRewriter,
		cacheKey:      opts.IndexCacheKey,
		etags:         make(map[string]string),
		indexes:       make(map[string]cachedIndex),
	}

	if raw, err := fs.ReadFile(dist, "index.html"); err == nil {
		h.rawIndex = raw
	} else if opts.Precompressed {
		if gz, err := fs.ReadFile(dist, "index.html.gz"); err == nil {
			if plain, err := gunzipAll(gz); err == nil {
				h.rawIndex = plain
			}
		}
	}
	if opts.EnableETag {
		h.precomputeETags("d:", dist)
		if opts.SharedFS != nil {
			h.precomputeETags("s:", opts.SharedFS)
		}
	}
	return h, nil
}

func (h *handler) precomputeETags(prefix string, fsys fs.FS) {
	_ = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(fsys, p)
		if err != nil {
			return nil
		}
		sum := sha256.Sum256(data)
		h.etags[prefix+p] = `"` + hex.EncodeToString(sum[:16]) + `"`
		return nil
	})
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	reqPath := r.URL.Path
	if h.isAPIPath(reqPath) {
		http.NotFound(w, r)
		return
	}
	if h.basePath != "/" {
		trimmed := strings.TrimSuffix(h.basePath, "/")
		if reqPath == trimmed {
			http.Redirect(w, r, h.basePath, http.StatusMovedPermanently)
			return
		}
		if !strings.HasPrefix(reqPath, h.basePath) {
			http.NotFound(w, r)
			return
		}
		reqPath = "/" + strings.TrimPrefix(reqPath, h.basePath)
	}

	cleanPath := strings.TrimPrefix(path.Clean("/"+reqPath), "/")
	if cleanPath == "" || cleanPath == "." {
		cleanPath = "index.html"
	}

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", h.csp)

	if cleanPath != "index.html" && fs.ValidPath(cleanPath) {
		if h.tryServeAsset(w, r, "d:", h.dist, cleanPath) {
			return
		}
		if h.shared != nil && h.tryServeAsset(w, r, "s:", h.shared, cleanPath) {
			return
		}
		// Never fall back to index.html for missing immutable dirs or static file extensions.
		if h.isImmutable(cleanPath) || h.isStaticExt(cleanPath) {
			http.NotFound(w, r)
			return
		}
	}

	if len(h.rawIndex) == 0 {
		http.NotFound(w, r)
		return
	}
	body, etag := h.renderIndex(r)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if etag != "" {
		w.Header().Set("ETag", etag)
		if matchETag(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (h *handler) tryServeAsset(w http.ResponseWriter, r *http.Request, prefix string, fsys fs.FS, cleanPath string) bool {
	if h.precompressed {
		etag := h.etags[prefix+cleanPath+".gz"]
		ok := servePrecompressed(w, r, fsys, cleanPath, etag, func(hdr http.Header) {
			if ct := contentTypeForPath(cleanPath); ct != "" {
				hdr.Set("Content-Type", ct)
			}
			if h.isImmutable(cleanPath) {
				hdr.Set("Cache-Control", "public, max-age=31536000, immutable")
			}
		})
		if ok {
			return true
		}
	}
	info, err := fs.Stat(fsys, cleanPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := fs.ReadFile(fsys, cleanPath)
	if err != nil {
		return false
	}
	if ct := contentTypeForPath(cleanPath); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if h.isImmutable(cleanPath) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	if h.enableETag {
		etag := h.etags[prefix+cleanPath]
		if etag != "" {
			w.Header().Set("ETag", etag)
			if matchETag(r.Header.Get("If-None-Match"), etag) {
				w.WriteHeader(http.StatusNotModified)
				return true
			}
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return true
}

func (h *handler) renderIndex(r *http.Request) ([]byte, string) {
	if h.rewriter == nil {
		var etag string
		if h.enableETag {
			etag = strongETag(h.rawIndex)
		}
		return h.rawIndex, etag
	}
	var key string
	if h.cacheKey != nil {
		key = h.cacheKey(r)
	}
	if key != "" {
		h.mu.Lock()
		if entry, ok := h.indexes[key]; ok {
			h.mu.Unlock()
			return entry.body, entry.etag
		}
		h.mu.Unlock()
	}
	body := h.rewriter(r, bytes.Clone(h.rawIndex))
	var etag string
	if h.enableETag {
		etag = strongETag(body)
	}
	if key != "" {
		h.mu.Lock()
		if len(h.indexes) >= h.maxCache {
			clear(h.indexes)
		}
		h.indexes[key] = cachedIndex{body: body, etag: etag}
		h.mu.Unlock()
	}
	return body, etag
}

func (h *handler) isAPIPath(p string) bool {
	for _, pfx := range h.apiPrefixes {
		if p == pfx || strings.HasPrefix(p, pfx+"/") {
			return true
		}
	}
	return false
}

func (h *handler) isImmutable(cleanPath string) bool {
	for _, dir := range h.immutableDirs {
		if cleanPath == strings.TrimSuffix(dir, "/") || strings.HasPrefix(cleanPath, dir) {
			return true
		}
	}
	return false
}

func (h *handler) isStaticExt(cleanPath string) bool {
	ext := strings.ToLower(path.Ext(cleanPath))
	if ext == "" {
		return false
	}
	_, ok := h.staticExts[ext]
	return ok
}

// ServePrecompressed serves cleanPath+".gz" directly for gzip clients or streams
// transparent gunzip output for clients without Accept-Encoding: gzip.
func ServePrecompressed(w http.ResponseWriter, r *http.Request, fsys fs.FS, cleanPath string, headers func(http.Header)) bool {
	return servePrecompressed(w, r, fsys, cleanPath, "", headers)
}

func servePrecompressed(w http.ResponseWriter, r *http.Request, fsys fs.FS, cleanPath, etag string, headers func(http.Header)) bool {
	gzPath := cleanPath + ".gz"
	info, err := fs.Stat(fsys, gzPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := fs.ReadFile(fsys, gzPath)
	if err != nil {
		return false
	}

	w.Header().Add("Vary", "Accept-Encoding")
	if headers != nil {
		headers(w.Header())
	} else if ct := contentTypeForPath(cleanPath); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	useGzip := acceptsGzip(r)
	if useGzip {
		w.Header().Set("Content-Encoding", "gzip")
	}
	if etag != "" {
		// Both variants are derived from the same compressed file.
		variant := "identity"
		if useGzip {
			variant = "gzip"
		}
		etag = strings.TrimSuffix(etag, `"`) + "-" + variant + `"`
		w.Header().Set("ETag", etag)
		if matchETag(r.Header.Get("If-None-Match"), etag) {
			w.WriteHeader(http.StatusNotModified)
			return true
		}
	}
	if useGzip {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
		return true
	}

	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		http.Error(w, "corrupted compressed asset", http.StatusInternalServerError)
		return true
	}
	defer func() { _ = gr.Close() }()

	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, gr)
	}
	return true
}

func normalizeBasePath(raw string) string {
	p := strings.TrimSpace(raw)
	if p == "" || p == "/" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	p = path.Clean(p)
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

func contentTypeForPath(cleanPath string) string {
	switch strings.ToLower(path.Ext(cleanPath)) {
	case ".js", ".mjs":
		return "application/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".json", ".map":
		return "application/json; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".html":
		return "text/html; charset=utf-8"
	default:
		if ct := mime.TypeByExtension(path.Ext(cleanPath)); ct != "" {
			return ct
		}
		return "application/octet-stream"
	}
}

func acceptsGzip(r *http.Request) bool {
	for _, hdr := range r.Header.Values("Accept-Encoding") {
		for part := range strings.SplitSeq(hdr, ",") {
			enc, params, _ := strings.Cut(strings.TrimSpace(part), ";")
			if !strings.EqualFold(strings.TrimSpace(enc), "gzip") {
				continue
			}
			if qZero(params) {
				return false
			}
			return true
		}
	}
	return false
}

func qZero(params string) bool {
	for p := range strings.SplitSeq(params, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return err == nil && f == 0
		}
	}
	return false
}

func strongETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func matchETag(ifNoneMatch, etag string) bool {
	if ifNoneMatch == "" || etag == "" {
		return false
	}
	for cand := range strings.SplitSeq(ifNoneMatch, ",") {
		c := strings.TrimSpace(cand)
		if c == "*" || c == etag {
			return true
		}
	}
	return false
}

func gunzipAll(data []byte) ([]byte, error) {
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer func() { _ = gr.Close() }()
	return io.ReadAll(gr)
}
