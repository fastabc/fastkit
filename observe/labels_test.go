package observe_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fastabc/fastkit/observe"
	"github.com/fastabc/fastkit/observe/prom"
)

func TestValidateLabels(t *testing.T) {
	t.Parallel()

	in := []observe.Label{
		{Name: "zone", Value: "us-east"},
		{Name: "env", Value: "prod"},
	}
	got, err := observe.ValidateLabels(in, "listener", "method")
	if err != nil {
		t.Fatalf("ValidateLabels error = %v", err)
	}
	if len(got) != 2 || got[0].Name != "env" || got[1].Name != "zone" {
		t.Fatalf("ValidateLabels sorted = %+v", got)
	}
	// Returned slice must be independent of input.
	in[0].Value = "mutated"
	if got[1].Value != "us-east" {
		t.Fatalf("ValidateLabels did not clone input: %+v", got)
	}

	if empty, err := observe.ValidateLabels(nil); err != nil || empty != nil {
		t.Fatalf("ValidateLabels(nil) = (%v, %v)", empty, err)
	}

	badCases := []struct {
		name     string
		labels   []observe.Label
		reserved []string
	}{
		{"invalid_name", []observe.Label{{Name: "1bad", Value: "v"}}, nil},
		{"colon_in_label", []observe.Label{{Name: "a:b", Value: "v"}}, nil},
		{"dunder_prefix", []observe.Label{{Name: "__internal", Value: "v"}}, nil},
		{"reserved_le", []observe.Label{{Name: "le", Value: "0.5"}}, nil},
		{"invalid_utf8", []observe.Label{{Name: "env", Value: "\xff"}}, nil},
		{"duplicate", []observe.Label{{Name: "env", Value: "a"}, {Name: "env", Value: "b"}}, nil},
		{"reserved_conflict", []observe.Label{{Name: "listener", Value: "http"}}, []string{"listener"}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := observe.ValidateLabels(tc.labels, tc.reserved...); err == nil {
				t.Fatalf("ValidateLabels(%+v) succeeded, want error", tc.labels)
			}
		})
	}
}

func TestWithLabels(t *testing.T) {
	t.Parallel()

	t.Run("nil_and_typed_nil_rejected", func(t *testing.T) {
		if _, err := observe.WithLabels(nil, observe.Label{Name: "env", Value: "prod"}); err == nil {
			t.Fatal("nil source accepted")
		}
		var nilReg *observe.Registry
		if _, err := observe.WithLabels(nilReg, observe.Label{Name: "env", Value: "prod"}); err == nil {
			t.Fatal("typed-nil source accepted")
		}
	})

	t.Run("empty_labels_passthrough", func(t *testing.T) {
		r := observe.NewRegistry()
		got, err := observe.WithLabels(r)
		if err != nil {
			t.Fatalf("WithLabels empty error = %v", err)
		}
		if got != r {
			t.Fatal("expected empty WithLabels to return original source")
		}
	})

	t.Run("attaches_without_mutating_underlying_samples", func(t *testing.T) {
		origLabels := []observe.Label{{Name: "route", Value: "api"}}
		base := observe.SourceFunc(func() []observe.Sample {
			return []observe.Sample{{
				Name:   "requests_total",
				Help:   "Total requests.",
				Kind:   observe.CounterKind,
				Value:  3,
				Labels: origLabels,
			}}
		})
		wrapped, err := observe.WithLabels(base, observe.Label{Name: "service", Value: "gateway"})
		if err != nil {
			t.Fatalf("WithLabels error = %v", err)
		}
		samples := wrapped.Snapshot()
		if err := observe.ValidateSnapshot(samples); err != nil {
			t.Fatalf("ValidateSnapshot error = %v", err)
		}
		if len(origLabels) != 1 {
			t.Fatalf("underlying labels mutated: %+v", origLabels)
		}
		if len(samples) != 1 || len(samples[0].Labels) != 2 {
			t.Fatalf("unexpected wrapped samples: %+v", samples)
		}

		rec := httptest.NewRecorder()
		prom.Handler(wrapped).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `requests_total{route="api",service="gateway"} 3`) {
			t.Fatalf("unexpected prometheus output:\n%s", rec.Body.String())
		}
	})

	t.Run("label_collision_rejected_on_validation_and_scrape", func(t *testing.T) {
		r := observe.NewRegistry()
		c, err := r.Counter("reqs_total", "Total.", observe.Label{Name: "service", Value: "inner"})
		if err != nil {
			t.Fatal(err)
		}
		c.Inc()
		wrapped, err := observe.WithLabels(r, observe.Label{Name: "service", Value: "outer"})
		if err != nil {
			t.Fatalf("WithLabels error = %v", err)
		}
		if err := observe.ValidateSnapshot(wrapped.Snapshot()); err == nil {
			t.Fatal("expected duplicate label collision to fail ValidateSnapshot")
		}
		rec := httptest.NewRecorder()
		prom.Handler(wrapped).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 on duplicate label collision", rec.Code)
		}
	})
}
