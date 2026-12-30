package trace_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/fastabc/fastkit/observe/trace"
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
			name:    "v00_unknown_flags_masked",
			raw:     "00-" + validTrace + "-" + validSpan + "-ff",
			wantTP:  "00-" + validTrace + "-" + validSpan + "-01",
			sampled: true,
			flags:   0x01,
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
			got, err := trace.ParseTraceParent(tc.raw)
			if err != nil {
				t.Fatalf("ParseTraceParent(%q) error = %v", tc.raw, err)
			}
			if !got.Valid() {
				t.Fatal("expected valid Context")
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
			got, err := trace.ParseTraceParent(tc.raw)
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
			trace.ParentHeader: {validTP, validTP},
			trace.StateHeader:  {"vendor=ok"},
		}
		if _, ok := trace.Extract(h); ok {
			t.Fatal("multiple traceparent headers must be rejected")
		}
		started := trace.ExtractOrStart(h)
		if !started.Valid() || started.TraceParent() == validTP || started.TraceState() != "" {
			t.Fatalf("ExtractOrStart fallback = (%q, state=%q), want fresh root without tracestate", started.TraceParent(), started.TraceState())
		}
	})

	t.Run("multiple_tracestate_merged", func(t *testing.T) {
		h := http.Header{
			trace.ParentHeader: {validTP},
			trace.StateHeader:  {" rojo=00f067aa0ba902b7 , ", "congo=t61rcWkgMzE, tenant1@sys=v1"},
		}
		tc, ok := trace.Extract(h)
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
		for i := range trace.MaxStateMembers + 1 {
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
				trace.ParentHeader: {validTP},
				trace.StateHeader:  {bad},
			}
			tc, ok := trace.Extract(h)
			if !ok {
				t.Fatalf("valid traceparent rejected due to bad tracestate %q", bad)
			}
			if tc.TraceState() != "" || !tc.StateDropped() {
				t.Fatalf("invalid tracestate %q was not marked dropped: got %q", bad, tc.TraceState())
			}
		}
	})

	t.Run("inject_clears_stale_tracestate", func(t *testing.T) {
		h := http.Header{
			trace.StateHeader: {"stale=old"},
		}
		tc := trace.New()
		tc.Inject(h)
		if got := h.Get(trace.ParentHeader); got != tc.TraceParent() {
			t.Fatalf("Traceparent = %q, want %q", got, tc.TraceParent())
		}
		if got := h.Get(trace.StateHeader); got != "" {
			t.Fatalf("stale Tracestate not cleared: %q", got)
		}

		tcWithState, err := tc.WithTraceState("rojo=1, congo=2")
		if err != nil {
			t.Fatalf("WithTraceState error = %v", err)
		}
		tcWithState.Inject(h)
		if got := h.Get(trace.StateHeader); got != "rojo=1,congo=2" {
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
	var zero trace.Context
	if zero.Valid() || zero.TraceID() != "" || zero.SpanID() != "" || zero.TraceParent() != "" {
		t.Fatalf("zero Context unexpectedly valid: %+v", zero)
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
	parent, err := trace.ParseTraceParent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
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
	var nilCtx context.Context
	if _, ok := trace.FromContext(nilCtx); ok {
		t.Fatal("nil context should not contain trace")
	}
	if _, ok := trace.FromContext(context.Background()); ok {
		t.Fatal("empty context should not contain trace")
	}
	ctx := trace.WithContext(nilCtx, parent)
	got, ok := trace.FromContext(ctx)
	if !ok || got != parent {
		t.Fatalf("FromContext = (%+v, %v), want %+v", got, ok, parent)
	}
	ctxBG := trace.WithContext(context.Background(), parent)
	if gotBG, ok := trace.FromContext(ctxBG); !ok || gotBG != parent {
		t.Fatalf("FromContext(ctxBG) = (%+v, %v), want %+v", gotBG, ok, parent)
	}
	// Invalid Context must not clobber existing valid context.
	ctx2 := trace.WithContext(ctx, zero)
	if got2, ok := trace.FromContext(ctx2); !ok || got2 != parent {
		t.Fatalf("invalid WithContext clobbered existing context: (%+v, %v)", got2, ok)
	}

	// FromParts validation.
	if _, ok := trace.FromParts([16]byte{}, parent.SpanIDBytes(), 1, ""); ok {
		t.Fatal("zero traceID accepted")
	}
	if _, ok := trace.FromParts(parent.TraceIDBytes(), [8]byte{}, 1, ""); ok {
		t.Fatal("zero spanID accepted")
	}
	if _, ok := trace.FromParts(parent.TraceIDBytes(), parent.SpanIDBytes(), 1, "bad\nstate"); ok {
		t.Fatal("invalid tracestate accepted")
	}
	rebuilt, ok := trace.FromParts(parent.TraceIDBytes(), parent.SpanIDBytes(), parent.TraceFlags(), parent.TraceState())
	if !ok || rebuilt.WithRemote(parent.IsRemote()) != parent {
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
				tc := trace.New()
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

func TestStateDroppedDiagnostic(t *testing.T) {
	parent := trace.New()
	for _, optional := range []string{"bad-key", "k=" + strings.Repeat("a", 257), strings.Repeat(",", trace.MaxStateBytes*4+1)} {
		result := parent.WithOptionalTraceState(optional)
		if result.TraceIDBytes() != parent.TraceIDBytes() || result.SpanIDBytes() != parent.SpanIDBytes() ||
			result.TraceState() != "" || !result.StateDropped() {
			t.Fatal("optional invalid state must retain IDs and report the drop")
		}
		if !result.ChildSpan().StateDropped() {
			t.Fatal("local child lost diagnostic")
		}
		cleared, err := result.WithTraceState("")
		if err != nil || cleared.StateDropped() || cleared.TraceState() != "" {
			t.Fatal("explicit clear must clear the diagnostic", err)
		}
	}
	for _, values := range [][]string{nil, {""}, {" , , "}, {" 	"}} {
		got, ok := trace.Extract(http.Header{trace.ParentHeader: {parent.TraceParent()}, trace.StateHeader: values})
		if !ok || got.StateDropped() || got.TraceState() != "" {
			t.Fatal("empty optional state is not a rejected state")
		}
	}
	state := parent.WithOptionalTraceState("a=1, b=2")
	if state.StateDropped() || state.TraceState() != "a=1,b=2" {
		t.Fatal("normalized valid optional state marked dropped")
	}
}
