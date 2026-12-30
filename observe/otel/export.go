package otel

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// Capture failures before the SDK forwards them to its error handler. Never
// install a global handler, retain response bodies or return exporter URLs.
var errTraceDelivery = errors.New("observe/otel: trace export failed")
var errMetricDelivery = errors.New("observe/otel: metric export failed")

var errMetricSource = errors.New("observe/otel: invalid metrics source")
var errHistogramDomain = errors.New("observe/otel: OTLP histogram requires an explicitly non-negative measurement domain")

type deliveryState struct{ trace, metric, source, domain atomic.Bool }

func (s *deliveryState) err() error {
	var es []error
	if s.trace.Load() {
		es = append(es, errTraceDelivery)
	}
	if s.metric.Load() {
		es = append(es, errMetricDelivery)
	}
	if s.source.Load() {
		es = append(es, errMetricSource)
	}
	if s.domain.Load() {
		es = append(es, errHistogramDomain)
	}
	return errors.Join(es...)
}

func safeError(err, kind error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errHistogramDomain) {
		return errHistogramDomain
	}
	if errors.Is(err, errMetricSource) {
		return errMetricSource
	}
	if errors.Is(err, context.Canceled) {
		return errors.Join(kind, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(kind, context.DeadlineExceeded)
	}
	return kind
}

type traceExporter struct {
	sdktrace.SpanExporter
	state     *deliveryState
	stopped   chan struct{}
	closeOnce sync.Once
}

func (e *traceExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := e.SpanExporter.ExportSpans(ctx, spans)
	if err != nil {
		e.state.trace.Store(true)
	}
	return safeError(err, errTraceDelivery)
}
func (e *traceExporter) Shutdown(ctx context.Context) error {
	defer e.closeOnce.Do(func() { close(e.stopped) })
	err := e.SpanExporter.Shutdown(ctx)
	if err != nil {
		e.state.trace.Store(true)
	}
	return safeError(err, errTraceDelivery)
}

type metricsExporter struct {
	sdkmetric.Exporter
	state *deliveryState
}

func (e *metricsExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	err := e.Exporter.Export(ctx, rm)
	if err != nil {
		e.state.metric.Store(true)
	}
	return safeError(err, errMetricDelivery)
}
