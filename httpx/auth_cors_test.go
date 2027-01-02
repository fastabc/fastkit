package httpx

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBearerExtractionRequiresOneUnambiguousCredential(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"Bearer abc._~+-/=", "abc._~+-/="}, {"bearer   token  ", "token"}, {"BEARER token", "token"}, {"Bearer opaque:token", "opaque:token"},
		{"Basic token", ""}, {"Bearer", ""}, {"Bearer tok en", ""}, {"Bearer tok\ten", ""},
		{"Bearer first,second", ""}, {"Bearer token\x00suffix", ""}, {"Bearer token\x7f", ""},
		{"Bearer token\u00a0suffix", ""}, {"Bearer token\u00a0", ""}, {"Bearer token\r\n", ""}, {"Bearer \xff", ""},
	} {
		if got := ExtractBearerHeader(tc.input); got != tc.want {
			t.Fatalf("unexpected extraction for fixture %q: valid=%v want=%v", tc.input, got != "", tc.want != "")
		}
	}
	if ExtractBearerToken(nil) != "" {
		t.Fatal("nil request accepted")
	}
	for _, headers := range [][]string{{"Bearer first", "Bearer second"}, {"Bearer first", "Basic second"}, {"Bearer first", "Bearer first"}, {"Bearer first, Bearer second"}} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, v := range headers {
			r.Header.Add("Authorization", v)
		}
		if ExtractBearerToken(r) != "" {
			t.Fatal("ambiguous authorization field accepted")
		}
	}

	br := httptest.NewRequest(http.MethodGet, "/", nil)
	br.Header.Set("Authorization", "Bearer tok_123")
	if ExtractBearerToken(br) != "tok_123" {
		t.Fatal("ExtractBearerToken mismatch")
	}
}

func TestCORSNeverPairsWildcardWithCredentials(t *testing.T) {
	h := WithCORS(CORSConfig{
		AllowedOrigins:   []string{"*", "https://app.example"},
		AllowCredentials: true,
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Evil origin preflight must be denied (wildcard ignored when AllowCredentials=true).
	req := httptest.NewRequest(http.MethodOptions, "/api", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil origin preflight = %d, want 403", rec.Code)
	}

	// Allowed origin gets exact echo + credentials.
	req2 := httptest.NewRequest(http.MethodGet, "/api", nil)
	req2.Header.Set("Origin", "https://app.example")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Header().Get("Access-Control-Allow-Origin") != "https://app.example" ||
		rec2.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("unexpected CORS headers: %v", rec2.Header())
	}
}

func TestCORSAmbiguousFieldsNeverGrantPermission(t *testing.T) {
	const origin = "https://app.example"
	for _, wildcard := range []bool{false, true} {
		config := CORSConfig{AllowedOrigins: []string{origin}, AllowCredentials: true, AllowPrivateNetwork: true}
		if wildcard {
			config.AllowedOrigins = []string{"*"}
			config.AllowCredentials = false
		}
		calls := 0
		h := WithCORS(config)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusOK) }))
		for _, tc := range []struct {
			origins, methods []string
		}{
			{[]string{origin, "https://other.example"}, []string{"POST"}},
			{[]string{origin, origin}, []string{"POST"}},
			{[]string{origin + ", https://other.example"}, []string{"POST"}},
			{[]string{origin}, []string{"POST", "GET"}},
			{[]string{origin}, []string{""}},
			{[]string{""}, []string{"POST"}},
		} {
			r := httptest.NewRequest(http.MethodOptions, "/api", nil)
			for _, v := range tc.origins {
				r.Header.Add("Origin", v)
			}
			for _, v := range tc.methods {
				r.Header.Add("Access-Control-Request-Method", v)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden || w.Header().Get("Access-Control-Allow-Origin") != "" || w.Header().Get("Access-Control-Allow-Credentials") != "" || calls != 0 {
				t.Fatalf("ambiguous preflight granted permission: %d", w.Code)
			}
		}
		// An ordinary request remains the responsibility of downstream CSRF
		// and authorization middleware. CORS only denies response permission.
		r := httptest.NewRequest(http.MethodPost, "/api", nil)
		r.Header.Add("Origin", origin)
		r.Header.Add("Origin", "https://other.example")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK || calls != 1 || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("ordinary denied-origin pass-through contract changed")
		}
		for _, private := range [][]string{{"true"}, {"true", "false"}, {"true", "true"}, nil} {
			r = httptest.NewRequest(http.MethodOptions, "/api", nil)
			r.Header.Set("Origin", origin)
			r.Header.Set("Access-Control-Request-Method", "POST")
			for _, v := range private {
				r.Header.Add("Access-Control-Request-Private-Network", v)
			}
			w = httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") == "" || !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Access-Control-Request-Private-Network") {
				t.Fatal("valid preflight or PNA cache variation missing")
			}
			got := w.Header().Get("Access-Control-Allow-Private-Network") == "true"
			if got != (len(private) == 1) {
				t.Fatal("ambiguous PNA request granted permission")
			}
		}
	}
}

// Exercise duplicate field rejection over actual net/http parsing, not just a
// manually populated request Header or ResponseRecorder.
func TestAmbiguousCredentialsAndCORSOnWire(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /bearer", func(w http.ResponseWriter, r *http.Request) {
		if ExtractBearerToken(r) == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.Handle("OPTIONS /cors", WithCORS(CORSConfig{AllowedOrigins: []string{"https://allowed.example"}, AllowCredentials: true})(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })))
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := srv.Client()
	for _, tc := range []struct {
		method, path, header string
		values               []string
		want                 int
	}{
		{"GET", "/bearer", "Authorization", []string{"Bearer first", "Bearer second"}, http.StatusUnauthorized},
		{"OPTIONS", "/cors", "Origin", []string{"https://allowed.example", "https://other.example"}, http.StatusForbidden},
	} {
		r, err := http.NewRequestWithContext(t.Context(), tc.method, srv.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range tc.values {
			r.Header.Add(tc.header, v)
		}
		if tc.method == http.MethodOptions {
			r.Header.Set("Access-Control-Request-Method", "POST")
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want || resp.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("wire status %d want %d", resp.StatusCode, tc.want)
		}
	}
}
