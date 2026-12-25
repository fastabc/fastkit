package httpx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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

func TestReadinessInvalidAndExpiredChecksFailClosed(t *testing.T) {
	laterCalled := false
	for _, tc := range []struct {
		name   string
		checks []HealthCheck
		want   int
	}{
		{"healthy", []HealthCheck{{"db", func(context.Context) error { return nil }}}, http.StatusOK},
		{"missing callback", []HealthCheck{{Name: "db"}}, http.StatusServiceUnavailable},
		{"missing name", []HealthCheck{{Check: func(context.Context) error { return nil }}}, http.StatusServiceUnavailable},
		{"duplicate name", []HealthCheck{{"db", func(context.Context) error { return nil }}, {"db", func(context.Context) error { return nil }}}, http.StatusServiceUnavailable},
		{"expired success", []HealthCheck{{"db", func(ctx context.Context) error { <-ctx.Done(); return nil }}, {"later", func(context.Context) error { laterCalled = true; return nil }}}, http.StatusServiceUnavailable},
		{"failure", []HealthCheck{{"db", func(context.Context) error { return errors.New("fixture-private-dsn") }}}, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			timeout := time.Second
			if tc.name == "expired success" {
				timeout = 5 * time.Millisecond
			}
			HealthHandler(HealthOptions{Checks: tc.checks, Timeout: timeout}).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if w.Code != tc.want || strings.Contains(w.Body.String(), "fixture-private-dsn") || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("readiness=%d want=%d", w.Code, tc.want)
			}
			if tc.want == http.StatusServiceUnavailable && (!strings.Contains(w.Body.String(), `"status":"unavailable"`) || !strings.Contains(w.Body.String(), `"failed"`)) {
				t.Fatal("missing unavailable/failed evidence")
			}
		})
	}
	if laterCalled {
		t.Fatal("called check after deadline")
	}
}

func TestPassiveHeadersFailClosedAndMissingBody(t *testing.T) {
	for _, value := range []string{"", "invalid-corp", "same-origin,cross-origin", "same-origin\r\n", "cross-origin\r\n"} {
		h := make(http.Header)
		SetPassiveHeaders(h, value)
		if h.Get("Cross-Origin-Resource-Policy") != "same-origin" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
			t.Fatal("ineffective passive isolation")
		}
	}
	for _, value := range []string{"same-origin", "same-site", "cross-origin"} {
		h := make(http.Header)
		SetPassiveHeaders(h, value)
		if h.Get("Cross-Origin-Resource-Policy") != value {
			t.Fatal("explicit valid CORP changed")
		}
	}
	w := httptest.NewRecorder()
	ServeUntrusted(w, httptest.NewRequest(http.MethodGet, "/missing", nil), UntrustedObject{MIMEType: "image/png"})
	if w.Code != http.StatusInternalServerError || w.Header().Get("Cross-Origin-Resource-Policy") != "same-origin" {
		t.Fatal("missing object didn't fail safely")
	}
}

type countBody struct {
	io.Reader
	read int
}

func (b *countBody) Read(p []byte) (int, error) { n, e := b.Reader.Read(p); b.read += n; return n, e }
func (*countBody) Close() error                 { return nil }

func TestDecodeKnownAndActualBodyLimits(t *testing.T) {
	for _, optional := range []bool{false, true} {
		decode := DecodeJSON
		if optional {
			decode = DecodeOptionalJSON
		}
		body := &countBody{Reader: strings.NewReader("!" + strings.Repeat("x", 2048))}
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Body = body
		r.ContentLength = 2049
		var dst map[string]any
		if err := decode(httptest.NewRecorder(), r, 8, &dst); !errors.Is(err, ErrBodyTooLarge) || body.read != 0 {
			t.Fatal("known oversized body not rejected before decoding", err, body.read)
		}
		body = &countBody{Reader: strings.NewReader(`{"k":"` + strings.Repeat("x", 128) + `"}`)}
		r = httptest.NewRequest(http.MethodPost, "/", nil)
		r.Body = body
		r.ContentLength = -1
		if err := decode(httptest.NewRecorder(), r, 8, &dst); !errors.Is(err, ErrBodyTooLarge) || body.read > 9 {
			t.Fatal("actual streamed body cap weakened", err, body.read)
		}
		r = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"k":1}`))
		if err := decode(httptest.NewRecorder(), r, 7, &dst); err != nil {
			t.Fatal("exact byte boundary rejected", err)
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
