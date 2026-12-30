// Package otel exports FastKit observe snapshots and native OpenTelemetry
// instruments through host-owned OTLP/HTTP pipelines.
package otel

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/fastabc/fastkit/observe"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// Config controls the explicitly owned OTLP/HTTP pipelines.
type Config struct {
	// Endpoint is the absolute HTTP(S) base URL of a collector, optionally
	// including a path prefix. Signal paths /v1/metrics and /v1/traces are
	// appended. For production, use HTTPS; HTTP is explicit plaintext.
	Endpoint string

	ServiceName    string
	ServiceVersion string
	// Attributes are resource attributes. service.name and service.version
	// are reserved for the corresponding fields above.
	Attributes []attribute.KeyValue
	// Headers are attached to both signal requests.
	Headers map[string]string
	// HTTPClient optionally supplies host transport/TLS/proxy customizations.
	// Its configuration is copied, not mutated. Its Transport remains owned
	// by the host; a default client uses normal Go HTTP transport settings.
	HTTPClient *http.Client

	// Metrics enables native SDK instruments even when Source is nil.
	// A non-nil Source also enables snapshot export. Source.Snapshot must
	// return promptly: the synchronous Source interface cannot be cancelled.
	// Do not record the same metric through both root and native APIs.
	Metrics bool
	Source  observe.Source
	Traces  bool
	// Interval defaults to one minute. Timeout defaults to ten seconds
	// (SDK export timeout and upper bound for an individual HTTP request).
	Interval time.Duration
	Timeout  time.Duration

	// Sampler defaults to parent-based sampling with all root spans sampled.
	// Production hosts should choose sampling appropriate to their volume.
	Sampler sdktrace.Sampler
}

// Runtime owns the providers, exporter workers and readers created by New.
// It never sets process-global providers or propagators. Do not copy it.
type Runtime struct {
	mp            *sdkmetric.MeterProvider
	reader        *sdkmetric.PeriodicReader
	native        bool
	tp            *sdktrace.TracerProvider
	processor     sdktrace.SpanProcessor
	traceExporter *traceExporter

	mu           sync.Mutex
	flushers     sync.WaitGroup
	shutdownDone chan struct{}
	shutdownErr  error
	stopBudget   time.Duration
	delivery     deliveryState
	traceStopped chan struct{}
}

// New creates the enabled pipelines. It starts exporter workers but opens no
// listener. Call Shutdown at host teardown, even if the caller's startup
// context is later cancelled. The startup context is not a lifetime context.
func New(ctx context.Context, cfg Config) (*Runtime, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	base, headers, res, client, err := prepareConfig(&cfg)
	if err != nil {
		return nil, err
	}
	r := &Runtime{native: cfg.Metrics, stopBudget: 2 * min(cfg.Timeout, time.Minute)}
	if cfg.Traces {
		exp, err := otlptracehttp.New(ctx,
			otlptracehttp.WithEndpointURL(base.JoinPath("v1", "traces").String()),
			otlptracehttp.WithHTTPClient(client),
			otlptracehttp.WithHeaders(headers),
			otlptracehttp.WithTimeout(cfg.Timeout),
			otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
			otlptracehttp.WithCompression(otlptracehttp.NoCompression),
		)
		if err != nil {
			return nil, errors.New("observe/otel: could not initialize trace exporter")
		}
		r.traceStopped = make(chan struct{})
		r.traceExporter = newTraceExporter(exp, &r.delivery, r.traceStopped)
		r.processor = sdktrace.NewBatchSpanProcessor(r.traceExporter,
			sdktrace.WithExportTimeout(cfg.Timeout),
			sdktrace.WithMaxQueueSize(2048),
			sdktrace.WithMaxExportBatchSize(512),
			sdktrace.WithBatchTimeout(5*time.Second),
		)
		r.tp = sdktrace.NewTracerProvider(
			sdktrace.WithResource(res),
			sdktrace.WithSampler(cfg.Sampler),
			sdktrace.WithSpanProcessor(r.processor),
		)
	}
	if cfg.Metrics || cfg.Source != nil {
		exp, err := otlpmetrichttp.New(ctx,
			otlpmetrichttp.WithEndpointURL(base.JoinPath("v1", "metrics").String()),
			otlpmetrichttp.WithHTTPClient(client),
			otlpmetrichttp.WithHeaders(headers),
			otlpmetrichttp.WithTimeout(cfg.Timeout),
			otlpmetrichttp.WithCompression(otlpmetrichttp.NoCompression),
			otlpmetrichttp.WithTemporalitySelector(sdkmetric.CumulativeTemporalitySelector),
		)
		if err != nil {
			// Startup failed after creating a trace worker. Always stop it;
			// do not tie cleanup to a potentially cancelled startup context.
			cleanup, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
			defer cancel()
			return nil, errors.Join(errors.New("observe/otel: could not initialize metrics exporter"), r.Shutdown(cleanup))
		}
		opts := []sdkmetric.PeriodicReaderOption{
			sdkmetric.WithInterval(cfg.Interval), sdkmetric.WithTimeout(cfg.Timeout), sdkmetric.WithMaxExportBatchSize(1024),
		}
		if cfg.Source != nil {
			opts = append(opts, sdkmetric.WithProducer(&metricsProducer{source: cfg.Source, state: &r.delivery}))
		}
		r.reader = sdkmetric.NewPeriodicReader(&metricsExporter{Exporter: exp, state: &r.delivery}, opts...)
		r.mp = sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(res),
			sdkmetric.WithCardinalityLimit(2000),
			sdkmetric.WithReader(r.reader),
		)
	}
	if err := ctx.Err(); err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
		defer cancel()
		return nil, errors.Join(err, r.Shutdown(cleanup))
	}
	return r, nil
}

// MeterProvider returns the native SDK metric provider, or a local no-op if
// native SDK metrics were disabled (including Source-only pipelines) or r is nil.
// The Runtime owns its lifecycle.
func (r *Runtime) MeterProvider() metric.MeterProvider {
	if r == nil || r.mp == nil || !r.native {
		return metricnoop.NewMeterProvider()
	}
	return r.mp
}

// TracerProvider returns the native SDK trace provider, or a local no-op if
// tracing was disabled or r is nil. The Runtime owns its lifecycle.
func (r *Runtime) TracerProvider() trace.TracerProvider {
	if r == nil || r.tp == nil {
		return tracenoop.NewTracerProvider()
	}
	return r.tp
}

// Propagator returns a W3C Trace Context Level 1 propagator for explicit host
// extraction and injection. It does not add baggage or change global state.
func (r *Runtime) Propagator() propagation.TextMapPropagator {
	return level1Propagator{}
}

// ForceFlush requests both enabled pipelines to export pending telemetry.
// It reports errors from either pipeline and respects the supplied context.
func (r *Runtime) ForceFlush(ctx context.Context) error {
	if err := checkContext(ctx); err != nil {
		return err
	}
	if r == nil {
		return errors.New("observe/otel: nil runtime")
	}
	r.mu.Lock()
	if r.shutdownDone != nil {
		r.mu.Unlock()
		return errors.New("observe/otel: runtime is shutting down or stopped")
	}
	r.flushers.Add(1)
	r.mu.Unlock()
	defer r.flushers.Done()
	return errors.Join(r.both(ctx, false), r.delivery.err())
}

// Shutdown begins a single owned shutdown and waits according to ctx. Canceling a
// waiter does not cancel other waiters or discard their terminal result. Each
// signal has an independent final-drain budget (twice Timeout, capped at two
// minutes). Completion means the owned pipelines stopped; any observed export
// failure is reported, and no collector persistence guarantee is implied. A
// host-provided Source or Transport must cooperate; callers can time out while
// a non-cooperative hook is still running.
func (r *Runtime) Shutdown(ctx context.Context) error {
	if ctx == nil {
		return errors.New("observe/otel: nil context")
	}
	if r == nil {
		return ctx.Err()
	}
	r.mu.Lock()
	if r.shutdownDone == nil {
		if e := ctx.Err(); e != nil {
			r.mu.Unlock()
			return e
		}
		r.shutdownDone = make(chan struct{})
		go r.stop(r.shutdownDone)
	}
	done := r.shutdownDone
	r.mu.Unlock()
	select {
	case <-done:
		return r.shutdownErr
	default:
	}
	select {
	case <-done:
		return r.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runtime) stop(done chan struct{}) {
	// No new flush is admitted after shutdownDone is set. Let admitted calls
	// finish before dismantling their providers.
	r.flushers.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), r.stopBudget)
	defer cancel()
	if r.traceExporter != nil {
		// The SDK final-drain worker creates new background contexts for
		// later batches. Stop those exports (and the active one) at the same
		// overall budget, while still waiting for actual worker retirement.
		stop := context.AfterFunc(ctx, func() { r.traceExporter.cancelLifetime(ctx.Err()) })
		defer stop()
	}
	e := r.both(ctx, true)
	// The trace SDK may return when the caller's budget expires before its
	// internal drain worker terminates. Its final exporter shutdown acknowledges
	// the end of every pending batch, including a late transport completion.
	if r.traceStopped != nil {
		<-r.traceStopped
	}
	r.shutdownErr = errors.Join(e, r.delivery.err())
	close(done)
}

func (r *Runtime) both(ctx context.Context, shutdown bool) error {
	// A blocked signal cannot prevent another from receiving its own flush or
	// shutdown. Both use the same caller-supplied budget.
	var traceErr error
	var wg sync.WaitGroup
	if r.tp != nil {
		wg.Go(func() {
			if !shutdown {
				traceErr = r.tp.ForceFlush(ctx)
				return
			}
			traceErr = r.tp.Shutdown(ctx)
			// The SDK provider can return before starting the processor's
			// shutdown (e.g. cancelled admission wait), or return nil after
			// an earlier shutdown. Always start our owned processor's drain.
			traceErr = errors.Join(traceErr, r.processor.Shutdown(ctx))
		})
	}
	var metricErr error
	if r.mp != nil {
		if shutdown {
			metricErr = r.mp.Shutdown(ctx)
			// The owned reader's shutdownOnce synchronizes even if the
			// provider was already stopped. It waits for its periodic worker
			// and then synchronously shuts down its exporter.
			if e := r.reader.Shutdown(ctx); !errors.Is(e, sdkmetric.ErrReaderShutdown) {
				metricErr = errors.Join(metricErr, e)
			}
		} else {
			metricErr = r.mp.ForceFlush(ctx)
		}
	}
	wg.Wait()
	return errors.Join(safeError(metricErr, errMetricDelivery), safeError(traceErr, errTraceDelivery))
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("observe/otel: nil context")
	}
	return ctx.Err()
}
