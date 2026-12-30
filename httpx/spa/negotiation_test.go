package spa

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func TestAvailableEncodingNegotiation(t *testing.T) {
	src := fstest.MapFS{"a.js.gz": {Data: gzipBytes(t, []byte("plain"))}, "b.js": {Data: []byte("plain")}, "index.html": {Data: []byte("shell")}}
	h, err := NewHandler(src, Options{Precompressed: true, EnableETag: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"GET", "HEAD"} {
		for _, tc := range []struct {
			path, accept, enc string
			status            int
		}{
			{"/a.js", "*;q=1, identity;q=0", "gzip", 200}, {"/a.js", "gzip;q=0, identity;q=0", "", 406},
			{"/a.js", "*;q=0", "", 406}, {"/a.js", "*;q=0, identity;q=0.3", "", 200},
			{"/a.js", "gzip;q=0.5, identity;q=0.7", "", 200}, {"/a.js", "*;q=0.9,gzip;q=0", "", 200},
			{"/a.js", "gzip, gzip;q=0, identity;q=0", "", 406}, {"/a.js", "*;q=1, gzip;q=x, identity;q=0", "", 406},
			{"/b.js", "identity;q=0, gzip", "", 406}, {"/", "identity;q=0", "", 406}, {"/missing.js", "*;q=0", "", 404},
		} {
			req := httptest.NewRequest(method, tc.path, nil)
			req.Header.Set("Accept-Encoding", tc.accept)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.status || w.Header().Get("Content-Encoding") != tc.enc {
				t.Errorf("%s %s %s: got %d %s", method, tc.path, tc.accept, w.Code, w.Header().Get("Content-Encoding"))
			}
			if tc.status != 404 && w.Header().Get("Vary") != "Accept-Encoding" {
				t.Errorf("missing Vary %s: %s", tc.path, w.Header())
			}
			if method == "HEAD" && tc.status != 404 && w.Body.Len() != 0 {
				t.Errorf("unexpected HEAD body %s", tc.path)
			}
			if tc.status == 406 && (w.Header().Get("ETag") != "" || w.Body.Len() != 0) {
				t.Errorf("representation leaked in 406: %s", tc.path)
			}
		}
	}
}

func TestModuleBundleIdentityNegotiation(t *testing.T) {
	files := fstest.MapFS{"main.js": {Data: []byte("plugin")}}
	for _, precompressed := range []bool{false, true} {
		h := NewModuleBundleHandler(ModuleBundleOptions{Precompressed: precompressed, EnableETag: true, AllowedModules: func() map[string]fs.FS { return map[string]fs.FS{"plugin": files} }})
		// ETag preconditions apply only after establishing an acceptable representation.
		tag := strongETag([]byte("plugin"))
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			for _, tc := range []struct {
				path, accept, etag string
				want               int
			}{
				{"/plugin/main.js", "identity", "", 200}, {"/plugin/main.js", "identity", tag, 304},
				{"/plugin/main.js", "gzip;q=0, identity;q=0", tag, 406}, {"/plugin/main.js", "gzip, identity;q=0", "", 406},
				{"/plugin/missing.js", "*;q=0", tag, 404}, {"/unknown/main.js", "*;q=0", "", 404},
			} {
				req := httptest.NewRequest(method, tc.path, nil)
				req.Header.Set("Accept-Encoding", tc.accept)
				req.Header.Set("If-None-Match", tc.etag)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != tc.want {
					t.Fatalf("precompressed=%t %s %s %q: got %d want %d", precompressed, method, tc.path, tc.accept, w.Code, tc.want)
				}
				if tc.want == 404 {
					continue
				}
				if w.Header().Get("Vary") != "Accept-Encoding" || tc.want == 406 && w.Header().Get("ETag") != "" || tc.want != 406 && w.Header().Get("ETag") != tag {
					t.Fatal(w.Header())
				}
				if (tc.want != 200 || method == http.MethodHead) && w.Body.Len() != 0 {
					t.Fatal("unexpected response body", w.Body.String())
				}
				if tc.want == 200 && method == http.MethodGet && w.Body.String() != "plugin" {
					t.Fatalf("GET body %q", w.Body.String())
				}
			}
		}
	}
}
