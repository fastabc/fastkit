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

type deliveryState struct{ trace, traceTimeout, metric, source, domain atomic.Bool }

func (s *deliveryState) err() error {
	var es []error
	if s.trace.Load() {
		es = append(es, errTraceDelivery)
	}
	if s.traceTimeout.Load() {
		es = append(es, context.DeadlineExceeded)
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
	// The SDK's own final drain uses background contexts for successive
	// batches. This lifetime stays open during normal operation; Runtime
	// cancels it at the independent final-drain deadline.
	lifetime       context.Context
	cancelLifetime context.CancelCauseFunc
}

func newTraceExporter(exp sdktrace.SpanExporter, state *deliveryState, stopped chan struct{}) *traceExporter {
	lifetime, cancel := context.WithCancelCause(context.Background())
	return &traceExporter{SpanExporter: exp, state: state, stopped: stopped, lifetime: lifetime, cancelLifetime: cancel}
}

func (e *traceExporter) result(err error) error {
	if err != nil {
		e.state.trace.Store(true)
		if errors.Is(err, context.DeadlineExceeded) {
			e.state.traceTimeout.Store(true)
		}
	}
	return safeError(err, errTraceDelivery)
}

func (e *traceExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if err := context.Cause(e.lifetime); err != nil {
		return e.result(err)
	}
	// Preserve the SDK's per-batch deadline and the owning runtime's drain
	// deadline, including cancellation of an export already in progress.
	exportCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := context.AfterFunc(e.lifetime, func() { cancel(context.Cause(e.lifetime)) })
	defer stop()
	// AfterFunc may not have executed yet if the lifetime closed concurrently.
	if err := context.Cause(e.lifetime); err != nil {
		return e.result(err)
	}
	err := e.SpanExporter.ExportSpans(exportCtx, spans)
	if err != nil && errors.Is(context.Cause(exportCtx), context.DeadlineExceeded) {
		// Cancellation of the child context may otherwise be reported as
		// context.Canceled despite the owning drain hitting its deadline.
		err = context.DeadlineExceeded
	}
	return e.result(err)
}

func (e *traceExporter) Shutdown(ctx context.Context) error {
	defer e.closeOnce.Do(func() {
		e.cancelLifetime(nil)
		close(e.stopped)
	})
	return e.result(e.SpanExporter.Shutdown(ctx))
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
