package otel

import (
	"context"

	"github.com/fastabc/fastkit/observe"
	"go.opentelemetry.io/otel/trace"
)

// SpanContextFromTraceContext converts a zero-dependency observe.TraceContext
// into a remote OpenTelemetry SpanContext. Invalid inputs yield an invalid SpanContext.
func SpanContextFromTraceContext(tc observe.TraceContext) trace.SpanContext {
	if !tc.Valid() {
		return trace.SpanContext{}
	}
	cfg := trace.SpanContextConfig{
		TraceID:    trace.TraceID(tc.TraceIDBytes()),
		SpanID:     trace.SpanID(tc.SpanIDBytes()),
		TraceFlags: trace.TraceFlags(tc.TraceFlags()),
		Remote:     true,
	}
	if raw := tc.TraceState(); raw != "" {
		if ts, err := trace.ParseTraceState(raw); err == nil {
			cfg.TraceState = ts
		}
	}
	return trace.NewSpanContext(cfg)
}

// TraceContextFromSpanContext converts a valid OpenTelemetry SpanContext into
// a zero-dependency observe.TraceContext.
func TraceContextFromSpanContext(sc trace.SpanContext) (observe.TraceContext, bool) {
	if !sc.IsValid() {
		return observe.TraceContext{}, false
	}
	return observe.NewTraceContextFromParts(
		[16]byte(sc.TraceID()),
		[8]byte(sc.SpanID()),
		byte(sc.TraceFlags()),
		sc.TraceState().String(),
	)
}

// ContextWithTraceContext attaches tc for both zero-dependency observe callers
// and downstream OpenTelemetry Tracer.Start calls without touching global state.
func ContextWithTraceContext(ctx context.Context, tc observe.TraceContext) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !tc.Valid() {
		return ctx
	}
	ctx = observe.WithTraceContext(ctx, tc)
	return trace.ContextWithRemoteSpanContext(ctx, SpanContextFromTraceContext(tc))
}
