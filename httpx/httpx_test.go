package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fastabc/fastkit/jsonx"
)

func TestDecodeJSONStrictAndOptional(t *testing.T) {
	var dst struct {
		A int `json:"a"`
	}
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1,"extra":2}`))
	w := httptest.NewRecorder()
	if err := DecodeJSON(w, r, 1024, &dst); !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("unknown field err = %v, want ErrInvalidJSON", err)
	}
	r2 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1} {}`))
	if err := DecodeJSON(w, r2, 1024, &dst); !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("trailing data err = %v, want ErrInvalidJSON", err)
	}
	r3 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1234567890}`))
	if err := DecodeJSON(w, r3, 8, &dst); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("body limit err = %v, want ErrBodyTooLarge", err)
	}
	r4 := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	dst.A = 7
	if err := DecodeOptionalJSON(w, r4, 1024, &dst); err != nil || dst.A != 7 {
		t.Fatalf("DecodeOptionalJSON empty = (%v, %d)", err, dst.A)
	}

	// Unified jsonx engine rejects duplicate keys and unpaired surrogates by default.
	rDup := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1,"a":2}`))
	if err := DecodeJSON(w, rDup, 1024, &dst); !errors.Is(err, ErrInvalidJSON) || !errors.Is(err, jsonx.ErrDuplicateKey) {
		t.Fatalf("duplicate key err = %v, want ErrInvalidJSON+jsonx.ErrDuplicateKey", err)
	}
	rSurr := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":"\uD800"}`))
	if err := DecodeJSON(w, rSurr, 1024, &dst); !errors.Is(err, ErrInvalidJSON) || !errors.Is(err, jsonx.ErrInvalidUTF8) {
		t.Fatalf("surrogate err = %v, want ErrInvalidJSON+jsonx.ErrInvalidUTF8", err)
	}
	// WithAllowUnknownFields and WithJSONOptions customize policy cleanly.
	rExtra := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":9,"extra":1}`))
	if err := DecodeJSON(w, rExtra, 1024, &dst, WithAllowUnknownFields()); err != nil || dst.A != 9 {
		t.Fatalf("WithAllowUnknownFields = (%v, %d)", err, dst.A)
	}
	rFold := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"a":1,"A":2}`))
	if err := DecodeJSON(w, rFold, 1024, &dst, WithJSONOptions(jsonx.Options{
		RequireObject: true,
		DuplicateKeys: jsonx.StructFold,
	})); !errors.Is(err, jsonx.ErrDuplicateKey) {
		t.Fatalf("StructFold err = %v, want jsonx.ErrDuplicateKey", err)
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

func TestServeUntrustedAndHealthAndBearer(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x.svg", nil)
	ServeUntrusted(rec, req, UntrustedObject{
		MIMEType: "image/svg+xml",
		Filename: "evil.svg",
		Body:     strings.NewReader("<svg/>"),
	})
	if !strings.Contains(rec.Header().Get("Content-Disposition"), "attachment") ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("unsafe passive headers: %v", rec.Header())
	}

	hh := HealthHandler(HealthOptions{
		Version: "v1.0.0",
		Checks: []HealthCheck{
			{Name: "db", Check: func(context.Context) error { return errors.New("secret dsn password") }},
		},
	})
	hr := httptest.NewRecorder()
	hh.ServeHTTP(hr, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if hr.Code != http.StatusServiceUnavailable || strings.Contains(hr.Body.String(), "secret") {
		t.Fatalf("health = (%d, %q)", hr.Code, hr.Body.String())
	}

	br := httptest.NewRequest(http.MethodGet, "/", nil)
	br.Header.Set("Authorization", "Bearer tok_123")
	if ExtractBearerToken(br) != "tok_123" {
		t.Fatal("ExtractBearerToken mismatch")
	}
}
