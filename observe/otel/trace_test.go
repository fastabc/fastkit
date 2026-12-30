package otel_test

import (
	"context"
	"net/http"
	"testing"

	fkotel "github.com/fastabc/fastkit/observe/otel"
	fktrace "github.com/fastabc/fastkit/observe/trace"
	sdkotel "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestTraceContextOTelBridgeRoundTripAndNoGlobals(t *testing.T) {
	beforeTP := sdkotel.GetTracerProvider()
	beforeMP := sdkotel.GetMeterProvider()
	beforeProp := sdkotel.GetTextMapPropagator()

	parent, err := fktrace.ParseTraceParent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if err != nil {
		t.Fatal(err)
	}
	parent, err = parent.WithTraceState("rojo=00f067aa0ba902b7,congo=t61rcWkgMzE")
	if err != nil {
		t.Fatal(err)
	}

	sc := fkotel.SpanContextFromTraceContext(parent)
	if !sc.IsValid() || !sc.IsRemote() || !sc.IsSampled() {
		t.Fatalf("SpanContextFromTraceContext = %+v, want valid remote sampled", sc)
	}
	if sc.TraceID().String() != parent.TraceID() || sc.SpanID().String() != parent.SpanID() {
		t.Fatalf("ids mismatch: otel=(%s,%s) observe=(%s,%s)", sc.TraceID(), sc.SpanID(), parent.TraceID(), parent.SpanID())
	}
	if sc.TraceState().String() != parent.TraceState() {
		t.Fatalf("tracestate = %q, want %q", sc.TraceState().String(), parent.TraceState())
	}

	roundTripped, ok := fkotel.TraceContextFromSpanContext(sc)
	if !ok || roundTripped != parent {
		t.Fatalf("TraceContextFromSpanContext = (%+v, %v), want %+v", roundTripped, ok, parent)
	}

	// Verify equivalence with PropagatorOf(nil) (W3C TraceContext propagator).
	prop := fkotel.PropagatorOf(nil)
	ctx := fkotel.ContextWithTraceContext(context.Background(), parent)
	if gotObs, ok := fktrace.FromContext(ctx); !ok || gotObs != parent {
		t.Fatalf("fktrace.FromContext = (%+v, %v), want %+v", gotObs, ok, parent)
	}
	if gotSC := trace.SpanContextFromContext(ctx); !gotSC.Equal(sc) {
		t.Fatalf("trace.SpanContextFromContext = %+v, want %+v", gotSC, sc)
	}

	carrier := propagation.HeaderCarrier(http.Header{})
	prop.Inject(ctx, carrier)
	extractedObs, ok := fktrace.Extract(http.Header(carrier))
	if !ok || extractedObs != parent {
		t.Fatalf("propagator -> fktrace.Extract = (%+v, %v), want %+v", extractedObs, ok, parent)
	}

	// Start a real local OTel SDK child span under ContextWithTraceContext.
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	defer func() { _ = tp.Shutdown(context.Background()) }()
	_, span := tp.Tracer("test").Start(ctx, "child-op")
	childSC := span.SpanContext()
	span.End()

	if childSC.TraceID().String() != parent.TraceID() || childSC.SpanID().String() == parent.SpanID() {
		t.Fatalf("child span did not inherit trace ID properly: %+v", childSC)
	}
	spans := exp.GetSpans()
	if len(spans) != 1 || spans[0].Parent.SpanID().String() != parent.SpanID() {
		t.Fatalf("recorded spans = %+v, want parent span %s", spans, parent.SpanID())
	}

	// Confirm global OTel state was never modified.
	if sdkotel.GetTracerProvider() != beforeTP || sdkotel.GetMeterProvider() != beforeMP || sdkotel.GetTextMapPropagator() != beforeProp {
		t.Fatal("global OTel state was mutated")
	}
}

func TestTraceContextOTelBridgeInvalidInputs(t *testing.T) {
	t.Parallel()

	var zero fktrace.Context
	if sc := fkotel.SpanContextFromTraceContext(zero); sc.IsValid() {
		t.Fatalf("invalid TraceContext yielded valid SpanContext: %+v", sc)
	}
	if tc, ok := fkotel.TraceContextFromSpanContext(trace.SpanContext{}); ok || tc.Valid() {
		t.Fatalf("invalid SpanContext yielded valid TraceContext: (%+v, %v)", tc, ok)
	}
	var nilCtx context.Context
	ctx := fkotel.ContextWithTraceContext(nilCtx, zero)
	if ctx == nil {
		t.Fatal("ContextWithTraceContext(nil, zero) returned nil")
	}
	if _, ok := fktrace.FromContext(ctx); ok {
		t.Fatal("invalid TraceContext stored in context")
	}
	if trace.SpanContextFromContext(ctx).IsValid() {
		t.Fatal("invalid SpanContext stored in context")
	}
}
