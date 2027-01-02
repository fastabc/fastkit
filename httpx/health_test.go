package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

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
}
