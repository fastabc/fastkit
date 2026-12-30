package otel

import (
	"context"

	fktrace "github.com/fastabc/fastkit/observe/trace"
	"go.opentelemetry.io/otel/trace"
)

// SpanContextFromTraceContext converts a zero-dependency fktrace.Context
// into an OpenTelemetry SpanContext with matching provenance. Invalid inputs yield an invalid SpanContext.
func SpanContextFromTraceContext(tc fktrace.Context) trace.SpanContext {
	if !tc.Valid() {
		return trace.SpanContext{}
	}
	cfg := trace.SpanContextConfig{
		TraceID:    trace.TraceID(tc.TraceIDBytes()),
		SpanID:     trace.SpanID(tc.SpanIDBytes()),
		TraceFlags: trace.TraceFlags(tc.TraceFlags()),
		Remote:     tc.IsRemote(),
	}
	if raw := tc.TraceState(); raw != "" {
		if ts, err := trace.ParseTraceState(raw); err == nil {
			cfg.TraceState = ts
		}
	}
	return trace.NewSpanContext(cfg)
}

// TraceContextFromSpanContext converts a valid OpenTelemetry SpanContext into
// a zero-dependency fktrace.Context.
func TraceContextFromSpanContext(sc trace.SpanContext) (fktrace.Context, bool) {
	if !sc.IsValid() {
		return fktrace.Context{}, false
	}
	tc, ok := fktrace.FromParts(
		[16]byte(sc.TraceID()),
		[8]byte(sc.SpanID()),
		byte(sc.TraceFlags()),
		"",
	)
	if !ok {
		return fktrace.Context{}, false
	}
	tc = tc.WithRemote(sc.IsRemote())
	// An optional upstream vendor state may exceed our local wire budget; identifiers remain valid.
	return tc.WithOptionalTraceState(sc.TraceState().String()), true
}

// CurrentTraceContext returns the actual SDK child when active, otherwise the FastKit context.
func CurrentTraceContext(ctx context.Context) (fktrace.Context, bool) {
	if ctx != nil {
		if tc, ok := TraceContextFromSpanContext(trace.SpanContextFromContext(ctx)); ok {
			// SpanContext has no diagnostic field. Keep the attached marker
			// if the SDK still represents that very same normalized span.
			if attached, present := fktrace.FromContext(ctx); present && attached.StateDropped() &&
				tc.TraceIDBytes() == attached.TraceIDBytes() && tc.SpanIDBytes() == attached.SpanIDBytes() &&
				tc.TraceFlags() == attached.TraceFlags() && tc.IsRemote() == attached.IsRemote() &&
				tc.TraceState() == attached.TraceState() {
				return attached, true
			}
			return tc, true
		}
	}
	return fktrace.FromContext(ctx)
}

// ContextWithTraceContext attaches tc for both zero-dependency observe callers
// and downstream OpenTelemetry Tracer.Start calls without touching global state.
func ContextWithTraceContext(ctx context.Context, tc fktrace.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if !tc.Valid() {
		return ctx
	}
	ctx = fktrace.WithContext(ctx, tc)
	return trace.ContextWithSpanContext(ctx, SpanContextFromTraceContext(tc))
}
