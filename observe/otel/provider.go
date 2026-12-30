package otel

import (
	"github.com/fastabc/fastkit/observe/internal/nilcheck"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// Provider supplies explicit OpenTelemetry meter and tracer providers without
// consulting process-global state. *Runtime implements Provider.
type Provider interface {
	MeterProvider() metric.MeterProvider
	TracerProvider() trace.TracerProvider
}

// Providers adapts caller-owned meter and tracer providers (such as in-process
// test readers/recorders or an external SDK) to Provider. Nil fields resolve to
// local no-op providers without touching process-global OpenTelemetry state.
type Providers struct {
	Meter  metric.MeterProvider
	Tracer trace.TracerProvider
}

var (
	_ Provider = (*Runtime)(nil)
	_ Provider = Providers{}
)

// MeterProvider returns p.Meter, or a local no-op when p.Meter is nil.
func (p Providers) MeterProvider() metric.MeterProvider {
	if nilcheck.Missing(p.Meter) {
		return metricnoop.NewMeterProvider()
	}
	return p.Meter
}

// TracerProvider returns p.Tracer, or a local no-op when p.Tracer is nil.
func (p Providers) TracerProvider() trace.TracerProvider {
	if nilcheck.Missing(p.Tracer) {
		return tracenoop.NewTracerProvider()
	}
	return p.Tracer
}

// MeterProviderOf returns p.MeterProvider(), or a local no-op when p or its
// returned provider is nil. Process-global providers are never consulted.
func MeterProviderOf(p Provider) metric.MeterProvider {
	if nilcheck.Missing(p) {
		return metricnoop.NewMeterProvider()
	}
	if mp := p.MeterProvider(); !nilcheck.Missing(mp) {
		return mp
	}
	return metricnoop.NewMeterProvider()
}

// TracerProviderOf returns p.TracerProvider(), or a local no-op when p or its
// returned provider is nil. Process-global providers are never consulted.
func TracerProviderOf(p Provider) trace.TracerProvider {
	if nilcheck.Missing(p) {
		return tracenoop.NewTracerProvider()
	}
	if tp := p.TracerProvider(); !nilcheck.Missing(tp) {
		return tp
	}
	return tracenoop.NewTracerProvider()
}

// PropagatorOf returns p's propagator when p implements
// interface{ Propagator() propagation.TextMapPropagator } and returns a non-nil
// value, or FastKit W3C Trace Context Level 1 otherwise. Global propagators are never read.
func PropagatorOf(p Provider) propagation.TextMapPropagator {
	if !nilcheck.Missing(p) {
		if pp, ok := p.(interface {
			Propagator() propagation.TextMapPropagator
		}); ok {
			if prop := pp.Propagator(); !nilcheck.Missing(prop) {
				return prop
			}
		}
	}
	return level1Propagator{}
}
