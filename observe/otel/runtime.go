// Package otel exports FastKit observe snapshots and native OpenTelemetry
// instruments through host-owned OTLP/HTTP pipelines.
package otel

import (
	"context"
	"errors"
	"net/http"
	"reflect"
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
	mp        *sdkmetric.MeterProvider
	native    bool
	tp        *sdktrace.TracerProvider
	processor sdktrace.SpanProcessor

	mu           sync.Mutex
	shutdownDone chan struct{}
	shutdownErr  error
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
	r := &Runtime{native: cfg.Metrics}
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
		r.processor = sdktrace.NewBatchSpanProcessor(exp,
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
			sdkmetric.WithInterval(cfg.Interval), sdkmetric.WithTimeout(cfg.Timeout),
		}
		if cfg.Source != nil {
			opts = append(opts, sdkmetric.WithProducer(newProducer(cfg.Source)))
		}
		r.mp = sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(res),
			sdkmetric.WithCardinalityLimit(2000),
			sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp, opts...)),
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

// Propagator returns a W3C Trace Context propagator for explicit host
// extraction and injection. It does not add baggage or change global state.
func (r *Runtime) Propagator() propagation.TextMapPropagator {
	return propagation.TraceContext{}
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
	closing := r.shutdownDone != nil
	r.mu.Unlock()
	if closing {
		return errors.New("observe/otel: runtime is shutting down or stopped")
	}
	return r.both(ctx, false)
}

// Shutdown stops both pipelines and flushes pending telemetry. The first
// non-cancelled call owns shutdown; concurrent callers may wait using their
// own contexts. Subsequent calls return the first shutdown's result. If the
// initiating context expires, pending exports may be lost even though the
// shutdown sequence has been initiated.
func (r *Runtime) Shutdown(ctx context.Context) error {
	if ctx == nil {
		return errors.New("observe/otel: nil context")
	}
	if r == nil {
		return ctx.Err()
	}
	r.mu.Lock()
	if done := r.shutdownDone; done != nil {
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
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return err
	}
	done := make(chan struct{})
	r.shutdownDone = done
	r.mu.Unlock()

	r.shutdownErr = r.both(ctx, true)
	close(done)
	return r.shutdownErr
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
			if traceErr != nil {
				// The SDK provider may stop admitting spans yet return on
				// ctx cancellation before it stops its span processor.
				// Explicitly stop our owned processor too (idempotent).
				traceErr = errors.Join(traceErr, r.processor.Shutdown(ctx))
			}
		})
	}
	var metricErr error
	if r.mp != nil {
		if shutdown {
			metricErr = r.mp.Shutdown(ctx)
		} else {
			metricErr = r.mp.ForceFlush(ctx)
		}
	}
	wg.Wait()
	return errors.Join(metricErr, traceErr)
}

func checkContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("observe/otel: nil context")
	}
	return ctx.Err()
}

func nilInterface(v any) bool {
	if v == nil {
		return true
	}
	switch x := reflect.ValueOf(v); x.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Interface, reflect.Slice:
		return x.IsNil()
	}
	return false
}
