package spa

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSPAHandlerPrecompressedETagSharedAndIsolation(t *testing.T) {
	dist := fstest.MapFS{
		"index.html":            {Data: []byte("<html><head></head><body>ok</body></html>")},
		"assets/app.js.gz":      {Data: gzipBytes(t, []byte("console.log(1)"))},
	}
	shared := fstest.MapFS{
		"assets/vendor.js.gz": {Data: gzipBytes(t, []byte("export const v=1"))},
	}
	h, err := NewHandler(dist, Options{
		BasePath:      "/console",
		APIPrefixes:   []string{"/api"},
		SharedFS:      shared,
		Precompressed: true,
		EnableETag:    true,
		IndexRewriter: func(_ *http.Request, raw []byte) []byte {
			return bytes.Replace(raw, []byte("<head>"), []byte(`<head><base href="/console/">`), 1)
		},
		IndexCacheKey: func(*http.Request) string { return "default" },
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Precompressed asset with gzip client + ETag 304.
	req := httptest.NewRequest(http.MethodGet, "/console/assets/app.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" ||
		!strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("gzip asset = (%d, %v)", rec.Code, rec.Header())
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}
	req304 := httptest.NewRequest(http.MethodGet, "/console/assets/app.js", nil)
	req304.Header.Set("Accept-Encoding", "gzip")
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match = %d, want 304", rec304.Code)
	}

	// 2. Transparent gunzip fallback for clients without Accept-Encoding: gzip.
	recPlain := httptest.NewRecorder()
	h.ServeHTTP(recPlain, httptest.NewRequest(http.MethodGet, "/console/assets/app.js", nil))
	if recPlain.Code != http.StatusOK || recPlain.Header().Get("Content-Encoding") != "" ||
		recPlain.Body.String() != "console.log(1)" {
		t.Fatalf("gunzip fallback = (%d, %q, %v)", recPlain.Code, recPlain.Body.String(), recPlain.Header())
	}

	// 3. SharedFS overlay serves vendor chunk.
	recShared := httptest.NewRecorder()
	h.ServeHTTP(recShared, httptest.NewRequest(http.MethodGet, "/console/assets/vendor.js", nil))
	if recShared.Code != http.StatusOK || recShared.Body.String() != "export const v=1" {
		t.Fatalf("shared asset = (%d, %q)", recShared.Code, recShared.Body.String())
	}

	// 4. API path and missing static extensions return 404 (never index.html).
	for _, p := range []string{"/api/v1/users", "/console/assets/missing.js", "/console/missing.css"} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, p, nil))
		if r.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, r.Code)
		}
	}

	// 5. Client-side SPA route returns rewritten index.html.
	recSPA := httptest.NewRecorder()
	h.ServeHTTP(recSPA, httptest.NewRequest(http.MethodGet, "/console/settings/tls", nil))
	if recSPA.Code != http.StatusOK || !strings.Contains(recSPA.Body.String(), `<base href="/console/">`) {
		t.Fatalf("SPA fallback = (%d, %q)", recSPA.Code, recSPA.Body.String())
	}
}

func TestModuleBundleAndLoopbackProxy(t *testing.T) {
	bundle := fstest.MapFS{
		"entry.js.gz": {Data: gzipBytes(t, []byte("export default {}"))},
	}
	mh := NewModuleBundleHandler(ModuleBundleOptions{
		AllowedModules: func() map[string]fs.FS { return map[string]fs.FS{"acme": bundle} },
		Precompressed:  true,
		EnableETag:     true,
	})
	rec := httptest.NewRecorder()
	mh.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/acme/entry.js", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "export default {}" ||
		rec.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Fatalf("module bundle = (%d, %q, %v)", rec.Code, rec.Body.String(), rec.Header())
	}
	recDeny := httptest.NewRecorder()
	mh.ServeHTTP(recDeny, httptest.NewRequest(http.MethodGet, "/unknown/entry.js", nil))
	if recDeny.Code != http.StatusNotFound {
		t.Fatalf("unknown module = %d, want 404", recDeny.Code)
	}

	// Dev proxy rejects non-loopback targets.
	if _, err := NewDevLoopbackProxy(DevProxyOptions{TargetURL: "http://example.com:5173"}); err == nil {
		t.Fatal("non-loopback dev proxy must be rejected")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "vite-ok")
	}))
	defer upstream.Close()
	ph, err := NewDevLoopbackProxy(DevProxyOptions{TargetURL: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	pr := httptest.NewRecorder()
	ph.ServeHTTP(pr, httptest.NewRequest(http.MethodGet, "/", nil))
	if pr.Code != http.StatusOK || pr.Body.String() != "vite-ok" {
		t.Fatalf("dev proxy = (%d, %q)", pr.Code, pr.Body.String())
	}
}

func TestVariantETags(t *testing.T) {
	files := fstest.MapFS{"app.js.gz": {Data: gzipBytes(t, []byte("hello"))}}
	app, err := NewHandler(files, Options{Precompressed: true, EnableETag: true})
	if err != nil {
		t.Fatal(err)
	}
	mod := NewModuleBundleHandler(ModuleBundleOptions{
		Precompressed:  true,
		EnableETag:     true,
		AllowedModules: func() map[string]fs.FS { return map[string]fs.FS{"mod": files} },
	})
	for path, h := range map[string]http.Handler{"/app.js": app, "/mod/app.js": mod} {
		get := func(enc, tag string, want int) string {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Accept-Encoding", enc)
			req.Header.Set("If-None-Match", tag)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != want || rec.Header().Get("Vary") != "Accept-Encoding" || rec.Header().Get("ETag") == "" {
				t.Errorf("%s %s: got %d, want %d, %v", path, enc, rec.Code, want, rec.Header())
			}
			return rec.Header().Get("ETag")
		}
		plain := get("identity", "", 200)
		gz := get("gzip", plain, 200)
		get("gzip", gz, 304)
		get("identity", gz, 200)
		get("gzip;q=0", plain, 304)
	}
}
