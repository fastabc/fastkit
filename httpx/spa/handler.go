package spa

import (
	"bytes"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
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
	ImmutableDirs []string    // defaults to ["assets/"]
	StaticExts    []string    // defaults to common web asset extensions
	SharedFS      fs.FS       // optional shared chunk overlay across UI bundles
	CSP           string      // defaults to strict same-origin CSP
	Precompressed bool        // serve *.gz with transparent gunzip fallback
	EnableETag    bool        // precompute SHA-256 ETags and answer If-None-Match (304)
	MaxIndexCache int         // defaults to 128 when IndexCacheKey is provided
	Limits        AssetLimits // bounded asset and expanded gzip budgets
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

	rawIndex     []byte
	rawIndexETag string
	limits       AssetLimits
	manifest     map[string]assetMeta
	mu           sync.Mutex
	indexes      map[string]cachedIndex
	indexBytes   int64
}

type cachedIndex struct {
	body []byte
	etag string
}

// NewHandler constructs an http.Handler serving a trusted UI distribution with
// optional SharedFS fallback. It performs a bounded streaming metadata scan;
// directory files must implement fs.ReadDirFile (as embed.FS and os.DirFS do).
// It retains only metadata and the index, not copies of all asset bytes.
// Mutable asset data is validated per read; reconstruct the handler after a
// distribution change to refresh the index and aggregate startup validation.
func NewHandler(dist fs.FS, opts Options) (http.Handler, error) {
	if dist == nil {
		return nil, errors.New("spa: dist fs.FS is required")
	}
	limits, err := normalizeLimits(opts.Limits)
	if err != nil {
		return nil, err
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
		limits:        limits,
		manifest:      make(map[string]assetMeta),
		indexes:       make(map[string]cachedIndex),
	}

	// Read and hash distributions within budget, retaining only metadata and
	// the index body; embedded asset contents are not duplicated in memory.
	budget := &assetBudget{limits: limits}
	if err := scanTree(dist, "d:", opts.Precompressed, budget, h.manifest); err != nil {
		return nil, err
	}
	if opts.SharedFS != nil {
		if err := scanTree(opts.SharedFS, "s:", opts.Precompressed, budget, h.manifest); err != nil {
			return nil, err
		}
	}
	if _, ok := h.manifest["d:index.html"]; ok {
		raw, err := readAsset(dist, "index.html", min(limits.MaxFileBytes, limits.MaxIndexBytes))
		if err != nil {
			return nil, err
		}
		h.rawIndex = raw
	} else if opts.Precompressed {
		if _, ok := h.manifest["d:index.html.gz"]; ok {
			gz, err := readAsset(dist, "index.html.gz", limits.MaxFileBytes)
			if err != nil {
				return nil, err
			}
			plain, err := gunzipBounded(gz, min(limits.MaxIndexBytes, limits.MaxDecompressedBytes))
			if err != nil {
				return nil, err
			}
			h.rawIndex = plain
		}
	}
	if opts.EnableETag && len(h.rawIndex) > 0 {
		h.rawIndexETag = strongETag(h.rawIndex)
	}
	return h, nil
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
		if h.isAPIPath(reqPath) {
			http.NotFound(w, r)
			return
		}
	}

	canonicalPath := path.Clean("/" + reqPath)
	if h.isAPIPath(canonicalPath) || h.basePath != "/" && h.isAPIPath(path.Clean(h.basePath+strings.TrimPrefix(canonicalPath, "/"))) {
		http.NotFound(w, r)
		return
	}
	cleanPath := strings.TrimPrefix(canonicalPath, "/")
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
	if !allowIdentity(w, r) {
		return
	}
	body, etag, err := h.renderIndex(r)
	if err != nil {
		http.Error(w, "invalid SPA index", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	if checkTagPreconditions(w, r) {
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func (h *handler) tryServeAsset(w http.ResponseWriter, r *http.Request, prefix string, fsys fs.FS, cleanPath string) bool {
	headers := func(hdr http.Header) {
		if ct := contentTypeForPath(cleanPath); ct != "" {
			hdr.Set("Content-Type", ct)
		}
		if h.isImmutable(cleanPath) {
			hdr.Set("Cache-Control", "public, max-age=31536000, immutable")
		}
	}
	if h.precompressed {
		meta, known := h.manifest[prefix+cleanPath+".gz"]
		if servePrecompressed(w, r, fsys, cleanPath, h.limits, meta, known, h.enableETag, headers) {
			return true
		}
	}
	data, err := readAsset(fsys, cleanPath, h.limits.MaxFileBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		http.Error(w, "invalid static asset", http.StatusInternalServerError)
		return true
	}
	if !allowIdentity(w, r) {
		return true
	}
	headers(w.Header())
	if h.enableETag {
		w.Header().Set("ETag", strongETag(data))
	}
	// ServeContent supplies length, ranges, HEAD and conditional semantics
	// without introducing an unbounded filesystem reader.
	http.ServeContent(w, r, path.Base(cleanPath), time.Time{}, bytes.NewReader(data))
	return true
}

func (h *handler) renderIndex(r *http.Request) ([]byte, string, error) {
	if h.rewriter == nil {
		return h.rawIndex, h.rawIndexETag, nil
	}
	var key string
	if h.cacheKey != nil {
		key = h.cacheKey(r)
		if len(key) > 1024 {
			key = ""
		}
	}
	if key != "" {
		h.mu.Lock()
		if entry, ok := h.indexes[key]; ok {
			h.mu.Unlock()
			return entry.body, entry.etag, nil
		}
		h.mu.Unlock()
	}
	body := h.rewriter(r, bytes.Clone(h.rawIndex))
	if int64(len(body)) > h.limits.MaxIndexBytes {
		return nil, "", ErrAssetLimit
	}
	var etag string
	if h.enableETag {
		etag = strongETag(body)
	}
	// Cache both entry count and retained byte size. A trusted rewriter is
	// responsible for its own allocation; this bound controls what we retain
	// and send. Clone its result to avoid later caller mutation of cached bytes.
	size := int64(len(body)) + int64(len(key))
	if key != "" && size <= h.limits.MaxIndexCacheBytes {
		h.mu.Lock()
		if entry, ok := h.indexes[key]; ok {
			h.indexBytes -= int64(len(entry.body)) + int64(len(key))
		}
		if len(h.indexes) >= h.maxCache || size > h.limits.MaxIndexCacheBytes-h.indexBytes {
			clear(h.indexes)
			h.indexBytes = 0
		}
		body = bytes.Clone(body)
		h.indexes[strings.Clone(key)] = cachedIndex{body: body, etag: etag}
		h.indexBytes += size
		h.mu.Unlock()
	}
	return body, etag, nil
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
