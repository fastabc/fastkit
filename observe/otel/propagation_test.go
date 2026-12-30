package otel_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	fkot "github.com/fastabc/fastkit/observe/otel"
	fktrace "github.com/fastabc/fastkit/observe/trace"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const wireParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-ff"

func TestUnifiedLevel1Propagators(t *testing.T) {
	var rt *fkot.Runtime
	for name, p := range map[string]propagation.TextMapPropagator{"runtime": rt.Propagator(), "fallback": fkot.PropagatorOf(nil)} {
		t.Run(name, func(t *testing.T) {
			long := "a=" + strings.Repeat("v", 225) + ",b=" + strings.Repeat("v", 225) + ",c=" + strings.Repeat("v", 215)
			h := http.Header{fktrace.ParentHeader: {wireParent}, fktrace.StateHeader: {long}}
			leaf, ok := fktrace.Extract(h)
			if !ok || !leaf.StateDropped() {
				t.Fatal("expected valid parent with dropped state")
			}
			ctx := p.Extract(context.Background(), propagation.HeaderCarrier(h))
			sc := trace.SpanContextFromContext(ctx)
			if !sc.IsValid() || !sc.IsRemote() || sc.TraceID() != trace.TraceID(leaf.TraceIDBytes()) || sc.SpanID() != trace.SpanID(leaf.SpanIDBytes()) || sc.TraceFlags() != trace.FlagsSampled {
				t.Fatal("SDK lost the L1 parent")
			}
			if attached, ok := fktrace.FromContext(ctx); !ok || attached != leaf {
				t.Fatal("ingress contexts differ")
			}
			if current, ok := fkot.CurrentTraceContext(ctx); !ok || current != leaf {
				t.Fatal("same-span bridge lost state drop marker")
			}
			h[fktrace.StateHeader] = []string{"a=1", " b=2"}
			valid := p.Extract(context.Background(), propagation.HeaderCarrier(h))
			if current, ok := fkot.CurrentTraceContext(valid); !ok || current.TraceState() != "a=1,b=2" || current.StateDropped() {
				t.Fatal("multi-header trace state not normalized")
			}
			h[fktrace.ParentHeader] = []string{wireParent, wireParent}
			if trace.SpanContextFromContext(p.Extract(context.Background(), propagation.HeaderCarrier(h))).IsValid() {
				t.Fatal("duplicate parent accepted")
			}

			// A real SDK child is currently active, not the root's attached context.
			tp := sdktrace.NewTracerProvider()
			defer func() { _ = tp.Shutdown(context.Background()) }()
			child, span := tp.Tracer("test").Start(valid, "child")
			defer span.End()
			head := http.Header{}
			p.Inject(child, propagation.HeaderCarrier(head))
			got, ok := fktrace.Extract(head)
			if !ok || got.TraceIDBytes() != leaf.TraceIDBytes() || got.SpanIDBytes() != [8]byte(span.SpanContext().SpanID()) || got.TraceFlags() != fktrace.FlagSampled {
				t.Fatal("wire identity not the SDK child")
			}
			// Native SDK supports L2 random and a larger vendor state. FastKit's
			// default wire contract is L1 and its optional state is bounded.
			ts, err := trace.ParseTraceState(long)
			if err != nil {
				t.Fatal(err)
			}
			sdk := sc.WithTraceFlags(trace.FlagsSampled | trace.FlagsRandom).WithTraceState(ts)
			sdkctx := trace.ContextWithSpanContext(context.Background(), sdk)
			if current, ok := fkot.CurrentTraceContext(sdkctx); !ok || !current.StateDropped() || current.TraceIDBytes() != leaf.TraceIDBytes() {
				t.Fatal("SDK conversion lost valid IDs or diagnostic")
			}
			head[fktrace.StateHeader] = []string{"stale=1"}
			p.Inject(sdkctx, propagation.HeaderCarrier(head))
			if !strings.HasSuffix(head.Get(fktrace.ParentHeader), "-01") || len(head.Values(fktrace.StateHeader)) != 0 {
				t.Fatal("L2 or stale state escaped L1 carrier")
			}
			m := propagation.MapCarrier{"tracestate": "stale=1"}
			p.Inject(sdkctx, m)
			if _, exists := m["tracestate"]; exists || !strings.HasSuffix(m.Get("traceparent"), "-01") {
				t.Fatal("stale generic map state was retained")
			}
		})
	}
}

type customPropagationProvider struct{ fkot.Providers }

func (customPropagationProvider) Propagator() propagation.TextMapPropagator {
	return propagation.Baggage{}
}

func TestExplicitHostPropagatorPreserved(t *testing.T) {
	if _, ok := fkot.PropagatorOf(customPropagationProvider{}).(propagation.Baggage); !ok {
		t.Fatal("adapter replaced explicit host propagator")
	}
}
