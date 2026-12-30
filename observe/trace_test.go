package observe_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/fastabc/fastkit/observe"
)

func TestParseTraceParentVectors(t *testing.T) {
	t.Parallel()
	const (
		validTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
		validSpan  = "00f067aa0ba902b7"
	)
	validCases := []struct {
		name    string
		raw     string
		wantTP  string
		sampled bool
		flags   byte
	}{
		{
			name:    "v00_sampled",
			raw:     "00-" + validTrace + "-" + validSpan + "-01",
			wantTP:  "00-" + validTrace + "-" + validSpan + "-01",
			sampled: true,
			flags:   0x01,
		},
		{
			name:    "v00_unsampled_with_ows",
			raw:     " \t00-" + validTrace + "-" + validSpan + "-00\t ",
			wantTP:  "00-" + validTrace + "-" + validSpan + "-00",
			sampled: false,
			flags:   0x00,
		},
		{
			name:    "v00_other_flags_preserved",
			raw:     "00-" + validTrace + "-" + validSpan + "-ff",
			wantTP:  "00-" + validTrace + "-" + validSpan + "-ff",
			sampled: true,
			flags:   0xff,
		},
		{
			name:    "future_v01_with_extension",
			raw:     "01-" + validTrace + "-" + validSpan + "-01-future-extra",
			wantTP:  "00-" + validTrace + "-" + validSpan + "-01",
			sampled: true,
			flags:   0x01,
		},
		{
			name:    "future_vfe_exact_len",
			raw:     "fe-" + validTrace + "-" + validSpan + "-00",
			wantTP:  "00-" + validTrace + "-" + validSpan + "-00",
			sampled: false,
			flags:   0x00,
		},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := observe.ParseTraceParent(tc.raw)
			if err != nil {
				t.Fatalf("ParseTraceParent(%q) error = %v", tc.raw, err)
			}
			if !got.Valid() {
				t.Fatal("expected valid TraceContext")
			}
			if got.TraceID() != validTrace || got.SpanID() != validSpan {
				t.Fatalf("ids = (%q, %q), want (%q, %q)", got.TraceID(), got.SpanID(), validTrace, validSpan)
			}
			if got.TraceFlags() != tc.flags || got.IsSampled() != tc.sampled {
				t.Fatalf("flags=%#x sampled=%v, want %#x %v", got.TraceFlags(), got.IsSampled(), tc.flags, tc.sampled)
			}
			if got.TraceParent() != tc.wantTP {
				t.Fatalf("TraceParent() = %q, want %q", got.TraceParent(), tc.wantTP)
			}
		})
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"short", "00-1234"},
		{"uppercase_trace_id", "00-4BF92F3577B34DA6A3CE929D0E0E4736-" + validSpan + "-01"},
		{"uppercase_span_id", "00-" + validTrace + "-00F067AA0BA902B7-01"},
		{"uppercase_version", "0A-" + validTrace + "-" + validSpan + "-01"},
		{"uppercase_flags", "00-" + validTrace + "-" + validSpan + "-0A"},
		{"version_ff", "ff-" + validTrace + "-" + validSpan + "-01"},
		{"zero_trace_id", "00-00000000000000000000000000000000-" + validSpan + "-01"},
		{"zero_span_id", "00-" + validTrace + "-0000000000000000-01"},
		{"v00_trailing_extension", "00-" + validTrace + "-" + validSpan + "-01-extra"},
		{"v01_missing_dash_before_extra", "01-" + validTrace + "-" + validSpan + "-01extra"},
		{"v01_trailing_empty_dash", "01-" + validTrace + "-" + validSpan + "-01-"},
		{"v01_control_char_in_extra", "01-" + validTrace + "-" + validSpan + "-01-bad\r\n"},
		{"leading_newline", "\n00-" + validTrace + "-" + validSpan + "-01"},
		{"trailing_cr", "00-" + validTrace + "-" + validSpan + "-01\r"},
		{"bad_delimiter", "00_" + validTrace + "-" + validSpan + "-01"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := observe.ParseTraceParent(tc.raw)
			if err == nil || got.Valid() {
				t.Fatalf("ParseTraceParent(%q) = (%v, %v), want invalid error", tc.raw, got, err)
			}
		})
	}
}

func TestExtractInjectAndTraceState(t *testing.T) {
	t.Parallel()
	const validTP = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"

	t.Run("multiple_traceparent_rejected", func(t *testing.T) {
		h := http.Header{
			observe.TraceParentHeader: {validTP, validTP},
			observe.TraceStateHeader:  {"vendor=ok"},
		}
		if _, ok := observe.ExtractTraceContext(h); ok {
			t.Fatal("multiple traceparent headers must be rejected")
		}
		started := observe.ExtractOrStartTrace(h)
		if !started.Valid() || started.TraceParent() == validTP || started.TraceState() != "" {
			t.Fatalf("ExtractOrStartTrace fallback = (%q, state=%q), want fresh root without tracestate", started.TraceParent(), started.TraceState())
		}
	})

	t.Run("multiple_tracestate_merged", func(t *testing.T) {
		h := http.Header{
			observe.TraceParentHeader: {validTP},
			observe.TraceStateHeader:  {" rojo=00f067aa0ba902b7 , ", "congo=t61rcWkgMzE, tenant1@sys=v1"},
		}
		tc, ok := observe.ExtractTraceContext(h)
		if !ok {
			t.Fatal("expected valid extraction")
		}
		wantState := "rojo=00f067aa0ba902b7,congo=t61rcWkgMzE,tenant1@sys=v1"
		if tc.TraceState() != wantState {
			t.Fatalf("TraceState() = %q, want %q", tc.TraceState(), wantState)
		}
	})

	t.Run("invalid_tracestate_dropped_preserving_traceparent", func(t *testing.T) {
		oversized := "k=" + strings.Repeat("a", 250) + ",k2=" + strings.Repeat("b", 260)
		var tooMany []string
		for i := range observe.MaxTraceStateMembers + 1 {
			tooMany = append(tooMany, fmt.Sprintf("k%d=v", i))
		}
		for _, bad := range []string{
			"k=bad\r\nvalue",
			"UPPER=1",
			"dup=1,dup=2",
			"noequals",
			"k= ",
			"k=a\tb",
			"k=a=b",
			"k=\x7f",
			oversized,
			strings.Join(tooMany, ","),
		} {
			h := http.Header{
				observe.TraceParentHeader: {validTP},
				observe.TraceStateHeader:  {bad},
			}
			tc, ok := observe.ExtractTraceContext(h)
			if !ok {
				t.Fatalf("valid traceparent rejected due to bad tracestate %q", bad)
			}
			if tc.TraceState() != "" {
				t.Fatalf("invalid tracestate %q was not dropped: got %q", bad, tc.TraceState())
			}
		}
	})

	t.Run("inject_clears_stale_tracestate", func(t *testing.T) {
		h := http.Header{
			observe.TraceStateHeader: {"stale=old"},
		}
		tc := observe.NewTraceContext()
		tc.Inject(h)
		if got := h.Get(observe.TraceParentHeader); got != tc.TraceParent() {
			t.Fatalf("Traceparent = %q, want %q", got, tc.TraceParent())
		}
		if got := h.Get(observe.TraceStateHeader); got != "" {
			t.Fatalf("stale Tracestate not cleared: %q", got)
		}

		tcWithState, err := tc.WithTraceState("rojo=1, congo=2")
		if err != nil {
			t.Fatalf("WithTraceState error = %v", err)
		}
		tcWithState.Inject(h)
		if got := h.Get(observe.TraceStateHeader); got != "rojo=1,congo=2" {
			t.Fatalf("injected Tracestate = %q", got)
		}
		cleared, err := tcWithState.WithTraceState(" \t ")
		if err != nil || cleared.TraceState() != "" {
			t.Fatalf("clearing tracestate failed: (%q, %v)", cleared.TraceState(), err)
		}
		if _, err := tc.WithTraceState("bad\r\n"); err == nil {
			t.Fatal("expected CRLF tracestate to error")
		}
	})
}

func TestTraceContextZeroChildAndContext(t *testing.T) {
	t.Parallel()
	var zero observe.TraceContext
	if zero.Valid() || zero.TraceID() != "" || zero.SpanID() != "" || zero.TraceParent() != "" {
		t.Fatalf("zero TraceContext unexpectedly valid: %+v", zero)
	}
	h := http.Header{}
	zero.Inject(h)
	if len(h) != 0 {
		t.Fatalf("zero Inject mutated header: %v", h)
	}
	if _, err := zero.WithTraceState("a=1"); err == nil {
		t.Fatal("expected zero WithTraceState to fail")
	}

	// ChildSpan on zero value creates a valid root trace.
	fromZero := zero.ChildSpan()
	if !fromZero.Valid() {
		t.Fatal("zero.ChildSpan() produced invalid context")
	}

	// ChildSpan on valid context preserves TraceID, flags, and TraceState with a fresh SpanID.
	parent, err := observe.ParseTraceParent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if err != nil {
		t.Fatal(err)
	}
	parent, err = parent.WithTraceState("vendor=abc")
	if err != nil {
		t.Fatal(err)
	}
	child := parent.ChildSpan()
	if !child.Valid() || child.TraceID() != parent.TraceID() || child.SpanID() == parent.SpanID() || child.TraceState() != "vendor=abc" || child.TraceFlags() != parent.TraceFlags() {
		t.Fatalf("unexpected child = %+v from parent = %+v", child, parent)
	}

	// Context propagation.
	if _, ok := observe.TraceContextFrom(nil); ok {
		t.Fatal("nil context should not contain trace")
	}
	if _, ok := observe.TraceContextFrom(context.Background()); ok {
		t.Fatal("empty context should not contain trace")
	}
	ctx := observe.WithTraceContext(nil, parent)
	got, ok := observe.TraceContextFrom(ctx)
	if !ok || got != parent {
		t.Fatalf("TraceContextFrom = (%+v, %v), want %+v", got, ok, parent)
	}
	ctxBG := observe.WithTraceContext(context.Background(), parent)
	if gotBG, ok := observe.TraceContextFrom(ctxBG); !ok || gotBG != parent {
		t.Fatalf("TraceContextFrom(ctxBG) = (%+v, %v), want %+v", gotBG, ok, parent)
	}
	// Invalid TraceContext must not clobber existing valid context.
	ctx2 := observe.WithTraceContext(ctx, zero)
	if got2, ok := observe.TraceContextFrom(ctx2); !ok || got2 != parent {
		t.Fatalf("invalid WithTraceContext clobbered existing context: (%+v, %v)", got2, ok)
	}

	// NewTraceContextFromParts validation.
	if _, ok := observe.NewTraceContextFromParts([16]byte{}, parent.SpanIDBytes(), 1, ""); ok {
		t.Fatal("zero traceID accepted")
	}
	if _, ok := observe.NewTraceContextFromParts(parent.TraceIDBytes(), [8]byte{}, 1, ""); ok {
		t.Fatal("zero spanID accepted")
	}
	if _, ok := observe.NewTraceContextFromParts(parent.TraceIDBytes(), parent.SpanIDBytes(), 1, "bad\nstate"); ok {
		t.Fatal("invalid tracestate accepted")
	}
	rebuilt, ok := observe.NewTraceContextFromParts(parent.TraceIDBytes(), parent.SpanIDBytes(), parent.TraceFlags(), parent.TraceState())
	if !ok || rebuilt != parent {
		t.Fatalf("rebuilt = (%+v, %v), want %+v", rebuilt, ok, parent)
	}
}

func TestTraceContextConcurrentGeneration(t *testing.T) {
	t.Parallel()
	const goroutines = 8
	const perG = 64
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range perG {
				tc := observe.NewTraceContext()
				if !tc.Valid() {
					errs <- fmt.Errorf("invalid root trace")
					return
				}
				child := tc.ChildSpan()
				if !child.Valid() || child.TraceID() != tc.TraceID() || child.SpanID() == tc.SpanID() {
					errs <- fmt.Errorf("invalid child span")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
