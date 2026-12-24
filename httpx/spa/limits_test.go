package spa

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/fstest"
)

func TestAssetTreeLimits(t *testing.T) {
	gz := gzipBytes(t, bytes.Repeat([]byte("x"), 64))
	for _, tc := range []struct {
		name         string
		dist, shared fstest.MapFS
		limits       AssetLimits
		want         error
	}{
		{"files", fstest.MapFS{"a": {Data: []byte("a")}, "b": {Data: []byte("b")}}, nil, AssetLimits{MaxFiles: 1}, ErrAssetLimit},
		{"directories", fstest.MapFS{"a/b/c": {Data: []byte("a")}}, nil, AssetLimits{MaxFiles: 1}, ErrAssetLimit},
		{"shared aggregate", fstest.MapFS{"a": {Data: []byte("abc")}}, fstest.MapFS{"b": {Data: []byte("def")}}, AssetLimits{MaxBytes: 5}, ErrAssetLimit},
		{"raw file", fstest.MapFS{"a": {Data: []byte("abc")}}, nil, AssetLimits{MaxFileBytes: 2}, ErrAssetLimit},
		{"gzip expansion", fstest.MapFS{"a.js.gz": {Data: gz}}, nil, AssetLimits{MaxDecompressedBytes: 63}, ErrAssetLimit},
		{"shared expansion aggregate", fstest.MapFS{"a.js.gz": {Data: gz}}, fstest.MapFS{"b.js.gz": {Data: gz}}, AssetLimits{MaxDecompressedBytes: 127}, ErrAssetLimit},
		{"bad gzip header", fstest.MapFS{"a.js.gz": {Data: []byte("not gzip")}}, nil, AssetLimits{}, ErrInvalidAsset},
		{"bad gzip trailer", fstest.MapFS{"a.js.gz": {Data: gz[:len(gz)-1]}}, nil, AssetLimits{}, ErrInvalidAsset},
		{"trailing gzip garbage", fstest.MapFS{"a.js.gz": {Data: append(bytes.Clone(gz), []byte("invalid")...)}}, nil, AssetLimits{}, ErrInvalidAsset},
		{"symlink", fstest.MapFS{"a": {Mode: fs.ModeSymlink, Data: []byte("other")}}, nil, AssetLimits{}, ErrInvalidAsset},
		{"index", fstest.MapFS{"index.html": {Data: []byte("index")}}, nil, AssetLimits{MaxIndexBytes: 4}, ErrAssetLimit},
		{"compressed index", fstest.MapFS{"index.html.gz": {Data: gz}}, nil, AssetLimits{MaxIndexBytes: 63}, ErrAssetLimit},
		{"negative limit", fstest.MapFS{"a": {Data: []byte("a")}}, nil, AssetLimits{MaxFiles: -1}, ErrAssetLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{EnableETag: true, Precompressed: true, Limits: tc.limits}
			if tc.shared != nil {
				opts.SharedFS = tc.shared
			}
			if _, err := NewHandler(tc.dist, opts); !errors.Is(err, tc.want) {
				t.Fatalf("want %v, got %v", tc.want, err)
			}
		})
	}
	// Exact size boundaries and concatenated gzip members are permitted.
	concat := append(bytes.Clone(gz), gz...)
	_, err := NewHandler(fstest.MapFS{"a.js.gz": {Data: concat}}, Options{Precompressed: true, Limits: AssetLimits{MaxFiles: 1, MaxBytes: int64(len(concat)), MaxFileBytes: int64(len(concat)), MaxDecompressedBytes: 128}})
	if err != nil {
		t.Fatalf("exact gzip boundary: %v", err)
	}
}

type countingFS struct {
	fs.FS
	reads map[string]int
}

func (c *countingFS) Open(name string) (fs.File, error) { c.reads[name]++; return c.FS.Open(name) }

func TestAssetGzipChangesAndDynamicBoundaries(t *testing.T) {
	original := gzipBytes(t, []byte("hello"))
	f := fstest.MapFS{"app.js.gz": {Data: original}, "index.html": {Data: []byte("index")}}
	static, err := NewHandler(f, Options{Precompressed: true, EnableETag: true, Limits: AssetLimits{MaxFileBytes: 128, MaxDecompressedBytes: 16}})
	if err != nil {
		t.Fatal(err)
	}
	tracked := &countingFS{FS: f, reads: map[string]int{}}
	dynamic := NewModuleBundleHandler(ModuleBundleOptions{AllowedModules: func() map[string]fs.FS { return map[string]fs.FS{"m": tracked} }, Precompressed: true, EnableETag: true, Limits: AssetLimits{MaxFileBytes: 128, MaxDecompressedBytes: 16}})
	get := func(h http.Handler, p, method, encoding, tag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, p, nil)
		req.Header.Set("Accept-Encoding", encoding)
		req.Header.Set("If-None-Match", tag)
		r := httptest.NewRecorder()
		h.ServeHTTP(r, req)
		if r.Code != want {
			t.Fatalf("%s %s %s got %d want %d", method, p, encoding, r.Code, want)
		}
		return r
	}
	old := get(static, "/app.js", http.MethodGet, "identity", "", 200).Header().Get("ETag")
	get(dynamic, "/m/app.js", http.MethodGet, "gzip", "", 200)
	if tracked.reads["app.js.gz"] != 1 {
		t.Fatalf("dynamic asset read %d times", tracked.reads["app.js.gz"])
	}
	// A replaced mutable file must not be served with the stale startup tag.
	f["app.js.gz"].Data = gzipBytes(t, []byte("world"))
	got := get(static, "/app.js", http.MethodGet, "identity", old, 200)
	if got.Body.String() != "world" || got.Header().Get("ETag") == old {
		t.Fatal("stale manifest on mutable file")
	}
	// Corrupted or over-expanded replacement is rejected before gzip or identity
	// status/body, even if the caller supplies a valid stale ETag or asks HEAD.
	for _, bad := range [][]byte{gzipBytes(t, bytes.Repeat([]byte("x"), 17)), bytes.Clone(original[:len(original)-1])} {
		f["app.js.gz"].Data = bad
		for p, h := range map[string]http.Handler{"/app.js": static, "/m/app.js": dynamic} {
			for _, encoding := range []string{"gzip", "identity"} {
				for _, method := range []string{http.MethodHead, http.MethodGet} {
					r := get(h, p, method, encoding, old, 500)
					if r.Header().Get("Content-Encoding") != "" || r.Header().Get("ETag") != "" {
						t.Fatal("invalid archive emitted representation headers")
					}
				}
			}
		}
	}
	f["raw.js"] = &fstest.MapFile{Data: make([]byte, 129)}
	get(static, "/raw.js", http.MethodGet, "identity", "", 500)
	get(dynamic, "/m/raw.js", http.MethodGet, "identity", "", 500)
}

func TestBoundedAssetRangesAndHEAD(t *testing.T) {
	plain := []byte("abcdefghij")
	gz := gzipBytes(t, plain)
	f := fstest.MapFS{"assets/a.js.gz": {Data: gz}, "assets/b.js": {Data: plain}, "index.html": {Data: []byte("index")}}
	h, err := NewHandler(f, Options{BasePath: "/console", APIPrefixes: []string{"/api"}, EnableETag: true, Precompressed: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, asset := range []string{"a.js", "b.js"} {
		req := httptest.NewRequest("GET", "/console/assets/"+asset, nil)
		req.Header.Set("Range", "bytes=2-4")
		r := httptest.NewRecorder()
		h.ServeHTTP(r, req)
		if r.Code != 206 || r.Body.String() != "cde" || r.Header().Get("Content-Range") != "bytes 2-4/10" {
			t.Fatalf("range %s: %d %q %v", asset, r.Code, r.Body, r.Header())
		}
		req = httptest.NewRequest("HEAD", "/console/assets/"+asset, nil)
		r = httptest.NewRecorder()
		h.ServeHTTP(r, req)
		if r.Code != 200 || r.Body.Len() != 0 || r.Header().Get("Content-Length") != "10" {
			t.Fatalf("head %s: %d %v", asset, r.Code, r.Header())
		}
	}
	req := httptest.NewRequest("HEAD", "/console/assets/a.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	r := httptest.NewRecorder()
	h.ServeHTTP(r, req)
	if r.Code != 200 || r.Body.Len() != 0 || r.Header().Get("Content-Length") != strconv.Itoa(len(gz)) || r.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("compressed HEAD: %d %v", r.Code, r.Header())
	}
	for _, p := range []string{"/api/notfound", "/console/api/notfound", "/console/x/../api/notfound", "/console/missing.js", "/console/assets/notfound"} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("GET", p, nil))
		if r.Code != 404 {
			t.Fatalf("fallback escaped isolation %q: %d", p, r.Code)
		}
	}
}

func TestIndexCacheByteLimit(t *testing.T) {
	h, err := NewHandler(fstest.MapFS{"index.html": {Data: []byte("x")}}, Options{
		Limits:        AssetLimits{MaxIndexBytes: 8, MaxIndexCacheBytes: 10},
		IndexCacheKey: func(r *http.Request) string { return r.URL.Path },
		IndexRewriter: func(r *http.Request, raw []byte) []byte {
			if r.URL.Path == "/large" {
				return make([]byte, 9)
			}
			return []byte("123456")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("GET", fmt.Sprintf("/x%d", i), nil))
		if r.Code != 200 {
			t.Fatal(r.Code)
		}
	}
	internal := h.(*handler)
	if len(internal.indexes) != 1 || internal.indexBytes > 10 {
		t.Fatalf("cache budget %d entries %d bytes", len(internal.indexes), internal.indexBytes)
	}
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("GET", "/large", nil))
	if r.Code != 500 {
		t.Fatal("oversized rewritten index emitted")
	}
}

// Benchmark startup with a large raw asset: exclusion of retained asset
// bodies is visible in allocations rather than inferred from file size.
func BenchmarkSPAStartupStreaming(b *testing.B) {
	data := make([]byte, 8<<20)
	dist := fstest.MapFS{"assets/app.js": {Data: data}, "index.html": {Data: []byte("index")}}
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		h, err := NewHandler(dist, Options{EnableETag: true})
		if err != nil || h == nil {
			b.Fatal(err)
		}
	}
}

// Adversarial metadata cannot bypass the read limit.
type lyingReader struct{ n int }

func (r *lyingReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	r.n += len(p)
	return len(p), nil
}
func TestCopyBoundedStopsReader(t *testing.T) {
	r := &lyingReader{}
	n, e := copyBounded(io.Discard, r, 32)
	if n != 32 || !errors.Is(e, ErrAssetLimit) || r.n != 33 {
		t.Fatalf("n=%d read=%d err=%v", n, r.n, e)
	}
}

func TestCanonicalAPIPathIsolation(t *testing.T) {
	dist := fstest.MapFS{"index.html": {Data: []byte("spa")}, "assets/app.js": {Data: []byte("js")}}
	for _, tc := range []struct {
		base, prefix string
		deny, allow  []string
	}{
		{"/", "/api", []string{"/api/status", "/x/../api/status", "/x/%2e%2e/api/status", "/api/%2e/status"}, []string{"/normal", "/x/../assets/app.js"}},
		{"/console", "/api", []string{"/console/api/status", "/console/x/../api/status", "/console/x/%2e%2e/api/status"}, []string{"/console/normal", "/console/x/../assets/app.js"}},
		{"/console", "/console/api", []string{"/console/api/status", "/console/x/../api/status", "/console/x/%2E%2E/api/status"}, []string{"/console/normal", "/console/x/../assets/app.js"}},
	} {
		h, err := NewHandler(dist, Options{BasePath: tc.base, APIPrefixes: []string{tc.prefix}})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range tc.deny {
			r := httptest.NewRecorder()
			h.ServeHTTP(r, httptest.NewRequest("GET", p, nil))
			if r.Code != 404 {
				t.Fatalf("base %s: API path %s returned %d", tc.base, p, r.Code)
			}
		}
		for _, p := range tc.allow {
			r := httptest.NewRecorder()
			h.ServeHTTP(r, httptest.NewRequest("GET", p, nil))
			if r.Code != 200 {
				t.Fatalf("base %s: static/SPA path %s returned %d", tc.base, p, r.Code)
			}
		}
	}
}

func TestIdentityStreamingPreconditionsAndQuality(t *testing.T) {
	h, err := NewHandler(fstest.MapFS{"a.js.gz": {Data: gzipBytes(t, []byte("abc"))}, "b.js": {Data: []byte("abc")}}, Options{Precompressed: true, EnableETag: true})
	if err != nil {
		t.Fatal(err)
	}
	get := func(method, path, encoding, ifMatch, ifNone, rangeValue string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Accept-Encoding", encoding)
		req.Header.Set("If-Match", ifMatch)
		req.Header.Set("If-None-Match", ifNone)
		req.Header.Set("Range", rangeValue)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, name := range []string{"/a.js", "/b.js"} {
		for _, method := range []string{"GET", "HEAD"} {
			enc := "identity"
			tag := get(method, name, enc, "", "", "").Header().Get("ETag")
			for _, tc := range []struct {
				match, none, rangeValue string
				status                  int
			}{
				{`"wrong"`, "", "", 412},
				{`"wrong"`, tag, "bytes=0-1", 412},
				{"W/" + tag, "", "", 412},
				{tag, "", "", 200},
				{"*", "", "", 200},
				{"", "W/" + tag, "", 304},
				{"", "*", "", 304},
			} {
				if r := get(method, name, enc, tc.match, tc.none, tc.rangeValue); r.Code != tc.status {
					t.Errorf("%s %s %+v: got %d", method, name, tc, r.Code)
				}
			}
		}
	}
	for _, enc := range []string{"gzip;q=invalid", "gzip;q=-1", "gzip;q=2", "gzip;q=NaN", "gzip;q=0.0001", "gzip;q=1;q=0"} {
		r := get("GET", "/a.js", enc, "", "", "")
		if r.Header().Get("Content-Encoding") != "" || r.Body.String() != "abc" {
			t.Errorf("%q selected gzip without valid positive q", enc)
		}
	}
	if r := get("GET", "/a.js", "gzip;q=0.5", "", "", ""); r.Header().Get("Content-Encoding") != "gzip" {
		t.Error("valid q ignored")
	}
}
