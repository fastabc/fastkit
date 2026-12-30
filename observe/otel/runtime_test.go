package otel

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/observe"
	api "go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestRuntimeTracesAndMetrics(t *testing.T) {
	ctx := testContext(t)
	var traceRequests, metricRequests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer fixture-token" ||
			r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Error("invalid export request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) == 0 {
			t.Error("empty export body")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/telemetry/v1/traces":
			var req collectortrace.ExportTraceServiceRequest
			if err := proto.Unmarshal(body, &req); err != nil {
				t.Errorf("decode trace: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, shared := range req.ResourceSpans {
				found := map[string]string{}
				for _, kv := range shared.Resource.Attributes {
					found[kv.Key] = kv.Value.GetStringValue()
				}
				if found["service.name"] != "test-service" || found["service.version"] != "1.0" || found["cluster"] != "fixture" {
					t.Errorf("wrong resource values: %v", found)
				}
				for _, scoped := range shared.ScopeSpans {
					if scoped.Scope.Name != "fixture" || len(scoped.Spans) != 1 {
						t.Errorf("unexpected scope: %v", scoped)
						continue
					}
					span := scoped.Spans[0]
					if span.Name != "request" || len(span.TraceId) != 16 || len(span.SpanId) != 8 || len(span.ParentSpanId) != 8 {
						t.Errorf("unexpected span: %v", span)
						continue
					}
					traceRequests.Add(1)
				}
			}
		case "/telemetry/v1/metrics":
			var req collectormetrics.ExportMetricsServiceRequest
			if err := proto.Unmarshal(body, &req); err != nil {
				t.Errorf("decode metrics: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			seen := map[string]bool{}
			for _, shared := range req.ResourceMetrics {
				for _, scoped := range shared.ScopeMetrics {
					for _, item := range scoped.Metrics {
						sum := item.GetSum()
						if sum == nil || len(sum.DataPoints) != 1 {
							continue
						}
						point := sum.DataPoints[0]
						if item.Name == "queue_total" && scoped.Scope.Name == observeScope && point.GetAsDouble() == 1 {
							seen["source"] = true
						}
						if item.Name == "native.requests" && scoped.Scope.Name == "fixture" && point.GetAsInt() == 1 {
							seen["native"] = true
						}
					}
				}
			}
			if !seen["source"] || !seen["native"] {
				t.Errorf("missing source or native metrics in mixed pipeline: %v", seen)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			metricRequests.Add(1)
		default:
			t.Errorf("unexpected endpoint path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer srv.Close()
	originalTracer, originalMeter, originalPropagator := api.GetTracerProvider(), api.GetMeterProvider(), api.GetTextMapPropagator()

	headers := map[string]string{"Authorization": "Bearer fixture-token"}
	client := srv.Client()
	originalTimeout := client.Timeout
	reg := observe.NewRegistry()
	c, err := reg.Counter("queue_total", "")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := New(ctx, Config{
		Endpoint: srv.URL + "/telemetry/", ServiceName: "test-service", ServiceVersion: "1.0",
		Attributes: []attribute.KeyValue{attribute.String("cluster", "fixture")},
		Headers:    headers, HTTPClient: client, Metrics: true, Source: reg, Traces: true, Interval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Shutdown(context.Background()) })
	headers["Authorization"] = "changed"
	if originalTimeout != client.Timeout {
		t.Fatal("runtime mutated host HTTP client")
	}
	tracer := rt.TracerProvider().Tracer("fixture")
	carrier := propagation.MapCarrier{
		"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
	}
	parent := rt.Propagator().Extract(ctx, carrier)
	if !trace.SpanContextFromContext(parent).IsRemote() {
		t.Fatal("missing remote parent context")
	}
	spanCtx, span := tracer.Start(parent, "request")
	out := propagation.MapCarrier{}
	rt.Propagator().Inject(spanCtx, out)
	if !strings.Contains(out["traceparent"], "4bf92f3577b34da6a3ce929d0e0e4736") {
		t.Fatal("child propagation changed trace")
	}
	span.End()
	native, err := rt.MeterProvider().Meter("fixture").Int64Counter("native.requests")
	if err != nil {
		t.Fatal(err)
	}
	native.Add(ctx, 1)
	c.Inc()
	if err := rt.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	if traceRequests.Load() != 1 || metricRequests.Load() == 0 {
		t.Fatalf("missing signal export: traces=%d metrics=%d", traceRequests.Load(), metricRequests.Load())
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := rt.Shutdown(ctx); err != nil {
				t.Errorf("shutdown: %v", err)
			}
		})
	}
	wg.Wait()
	if err := rt.ForceFlush(ctx); err == nil {
		t.Fatal("flush accepted after shutdown")
	}
	if api.GetTracerProvider() != originalTracer || api.GetMeterProvider() != originalMeter {
		t.Fatal("runtime replaced global providers")
	}
	// TextMapPropagator interface implementations need not be comparable.
	if len(api.GetTextMapPropagator().Fields()) != len(originalPropagator.Fields()) {
		t.Fatal("runtime changed global propagator")
	}
}

func TestRuntimeValidation(t *testing.T) {
	base := Config{Endpoint: "http://127.0.0.1:4318", ServiceName: "fixture", Metrics: true}
	tests := map[string]func(*Config){
		"no signal":         func(c *Config) { c.Metrics = false },
		"no service":        func(c *Config) { c.ServiceName = "" },
		"no endpoint":       func(c *Config) { c.Endpoint = "" },
		"relative endpoint": func(c *Config) { c.Endpoint = "localhost:4318" },
		"user info":         func(c *Config) { c.Endpoint = "https://secret@example.invalid" },
		"query":             func(c *Config) { c.Endpoint = "https://example.invalid?secret=value" },
		"fragment":          func(c *Config) { c.Endpoint = "https://example.invalid#secret" },
		"port":              func(c *Config) { c.Endpoint = "https://example.invalid:65536" },
		"typed nil":         func(c *Config) { c.Source = (*observe.Registry)(nil) },
		"interval":          func(c *Config) { c.Interval = -time.Second },
		"timeout":           func(c *Config) { c.Timeout = -time.Second },
		"bad header":        func(c *Config) { c.Headers = map[string]string{"Authorization": "bad\nsecret"} },
		"managed header":    func(c *Config) { c.Headers = map[string]string{"content-type": "custom"} },
		"duplicate header":  func(c *Config) { c.Headers = map[string]string{"Authorization": "1", "authorization": "2"} },
		"duplicate attr":    func(c *Config) { c.Attributes = []attribute.KeyValue{attribute.Int("x", 1), attribute.Int("x", 2)} },
		"reserved attr":     func(c *Config) { c.Attributes = []attribute.KeyValue{attribute.String("service.name", "secret")} },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := base
			mutate(&cfg)
			rt, err := New(context.Background(), cfg)
			if err == nil {
				_ = rt.Shutdown(context.Background())
				t.Fatal("accepted invalid configuration")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatal("returned confidential input")
			}
		})
	}
	// A nil Context is intentionally invalid here; verify rejection.
	if _, err := New(nil, base); err == nil { //nolint:staticcheck // Exercise the invalid-context contract.
		t.Fatal("accepted nil context")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New(ctx, base); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled startup: %v", err)
	}
}

func TestRuntimeTimeoutAndCancelledShutdown(t *testing.T) {
	var entered atomic.Bool
	release := make(chan struct{})
	once := sync.OnceFunc(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered.Store(true)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer once()
	client := srv.Client() // no timeout
	rt, err := New(testContext(t), Config{Endpoint: srv.URL, ServiceName: "fixture", Metrics: true,
		HTTPClient: client, Timeout: 60 * time.Millisecond, Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := rt.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancelled shutdown, got %v", err)
	}
	_, span := rt.TracerProvider().Tracer("disabled").Start(context.Background(), "noop")
	if span.IsRecording() {
		t.Fatal("disabled trace provider recorded")
	}
	span.End()
	c, _ := rt.MeterProvider().Meter("fixture").Int64Counter("native")
	c.Add(context.Background(), 1)
	start := time.Now()
	if err := rt.ForceFlush(testContext(t)); err == nil || time.Since(start) > 2*time.Second || !entered.Load() {
		t.Fatalf("stalled request did not fail within bounded time: %v", err)
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
	defer shutdownCancel()
	err = rt.Shutdown(shutdownCtx)
	if err == nil || rt.Shutdown(context.Background()) != err {
		t.Fatalf("expected stable failed shutdown result: %v", err)
	}
	once()
}

func TestRuntimeConcurrentShutdownWaitCancellation(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	once := sync.OnceFunc(func() { close(release) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer srv.Close()
	defer once()
	ctx := testContext(t)
	reg := observe.NewRegistry()
	c, err := reg.Counter("queue_total", "")
	if err != nil {
		t.Fatal(err)
	}
	c.Inc()
	rt, err := New(ctx, Config{Endpoint: srv.URL, ServiceName: "fixture", Source: reg, Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- rt.Shutdown(ctx) }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first shutdown did not export")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := rt.Shutdown(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting shutdown ignored its context: %v", err)
	}
	once()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := rt.Shutdown(context.Background()); err != nil {
		t.Fatalf("repeated shutdown: %v", err)
	}
}

func TestRuntimeTraceOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("never-sampled trace must not be exported")
	}))
	defer srv.Close()
	ctx := testContext(t)
	rt, err := New(ctx, Config{Endpoint: srv.URL, ServiceName: "fixture", Traces: true, Sampler: sdktrace.NeverSample()})
	if err != nil {
		t.Fatal(err)
	}
	_, span := rt.TracerProvider().Tracer("fixture").Start(ctx, "ignored")
	if span.IsRecording() {
		t.Fatal("trace sampler ignored")
	}
	span.End()
	if err := rt.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeSourceOnly(t *testing.T) {
	var metrics atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/metrics" {
			t.Error("source-only runtime exported another signal")
		}
		metrics.Add(1)
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer srv.Close()
	reg := observe.NewRegistry()
	c, err := reg.Counter("queued_total", "")
	if err != nil {
		t.Fatal(err)
	}
	c.Inc()
	ctx := testContext(t)
	rt, err := New(ctx, Config{Endpoint: srv.URL, ServiceName: "fixture", Source: reg, Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, isSDK := rt.MeterProvider().(*sdkmetric.MeterProvider); isSDK {
		t.Fatal("source-only runtime exposed native SDK instruments")
	}
	_, span := rt.TracerProvider().Tracer("disabled").Start(ctx, "noop")
	if span.IsRecording() {
		t.Fatal("source-only runtime recorded spans")
	}
	span.End()
	if err := rt.Shutdown(ctx); err != nil || metrics.Load() == 0 {
		t.Fatalf("missing final source-only export: %v", err)
	}
}

func TestRuntimeNoRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("export unexpectedly followed a redirect")
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	ctx := testContext(t)
	rt, err := New(ctx, Config{Endpoint: srv.URL, ServiceName: "fixture", Metrics: true, Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	c, _ := rt.MeterProvider().Meter("fixture").Int64Counter("native")
	c.Add(ctx, 1)
	if err := rt.ForceFlush(ctx); err == nil {
		t.Fatal("redirect did not report an export error")
	}
	_ = rt.Shutdown(ctx)
}

func TestProviderContractAndNilRuntime(t *testing.T) {
	var nilRT *Runtime
	if nilRT.MeterProvider() == nil || nilRT.TracerProvider() == nil || nilRT.Propagator() == nil {
		t.Fatal("nil Runtime must return local no-op providers and propagator")
	}
	if err := nilRT.ForceFlush(context.Background()); err == nil {
		t.Fatal("nil Runtime ForceFlush should error")
	}
	if err := nilRT.Shutdown(context.Background()); err != nil {
		t.Fatalf("nil Runtime Shutdown = %v", err)
	}
	var nilCtx context.Context
	if err := nilRT.Shutdown(nilCtx); err == nil {
		t.Fatal("nil Runtime Shutdown(nil) should error")
	}

	var nilMP *sdkmetric.MeterProvider
	var nilTP *sdktrace.TracerProvider
	for _, p := range []Provider{nil, nilRT, Providers{}, Providers{Meter: nilMP, Tracer: nilTP}} {
		mp := MeterProviderOf(p)
		tp := TracerProviderOf(p)
		if _, isSDK := mp.(*sdkmetric.MeterProvider); isSDK {
			t.Fatalf("provider %T resolved to SDK meter provider", p)
		}
		_, span := tp.Tracer("noop").Start(context.Background(), "noop")
		if span.IsRecording() {
			t.Fatalf("provider %T resolved to recording tracer", p)
		}
		span.End()
		if len(PropagatorOf(p).Fields()) == 0 {
			t.Fatalf("provider %T returned empty propagator", p)
		}
	}

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	p := Providers{Meter: mp, Tracer: tp}
	if MeterProviderOf(p) != mp || TracerProviderOf(p) != tp {
		t.Fatal("Providers did not preserve caller-owned SDK providers")
	}
}
