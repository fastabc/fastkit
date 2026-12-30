# OpenTelemetry adapter

[中文文档](README.zh.md) · [FastKit](../../README.md)

An optional Go 1.26+ module providing a host-owned OpenTelemetry runtime for
direct OTLP/HTTP metrics and traces. It depends on the official OpenTelemetry
SDK and exporters; importing only `github.com/fastabc/fastkit/observe` leaves
all those dependencies outside the root SDK. Prefer the root registry and a
private scrape handler when Prometheus or a Collector's Prometheus receiver
is sufficient.

The adapter is **not yet published**. Develop in the FastKit source tree with
`make test-submodules` or `make lint MODULES=observe/otel`. Its pending v0.3.8
root dependency requires publication and independent verification before the
adapter can be released; see [release qualification](../../docs/releasing.md).

## Explicit runtime and lifecycle

```go
// Imports: context, time, github.com/fastabc/fastkit/observe,
// and github.com/fastabc/fastkit/observe/otel.
func newTelemetry(ctx context.Context, r *observe.Registry) (*otel.Runtime, error) {
	return otel.New(ctx, otel.Config{
		ServiceName: "example",
		Endpoint:    "https://collector.example:4318",
		Metrics:     true,
		Source:      r,
		Traces:      true,
		Interval:    30 * time.Second,
		Timeout:     5 * time.Second,
	})
}
```

```go
// Import time and context.
func stopTelemetry(rt *otel.Runtime) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return rt.Shutdown(ctx)
}
```

Supply an operator-controlled HTTPS endpoint; it is the OTLP base URL, not a
signal-specific path. The standard signal paths are appended. HTTP is explicit
plaintext; prefer HTTPS or a trusted local collector. Do not derive
collector addresses, request headers or resource attributes from untrusted
requests or expose credentials in logs. A custom HTTP client can supply host
trust roots or transport policy; a supplied client/transport remains host-owned.
The default client refuses redirects. Explicit resource metadata takes
precedence over SDK `OTEL_RESOURCE_ATTRIBUTES`; keep the environment free of
sensitive attributes too. The host decides which signals to enable and
manages its listeners. The runtime installs no global providers.

Reuse the root registry for both Prometheus and OTLP metrics. The optional
`Source` exports a snapshot of the same counter/gauge/histogram series at each
collection. Counters and classic histogram buckets retain cumulative
temporality and use their actual registration time; a custom source without
`Sample.StartTime` leaves that timestamp unspecified. Register only a finite
set of label values and never put job/request IDs or secrets in labels. A
histogram of signed observations may have a non-monotonic sum; do not treat
that sum as a counter. Snapshot sources retain their metric names under the
`github.com/fastabc/fastkit/observe` instrumentation scope; native instruments
can specify units and an independent scope.

A non-nil `Source` alone enables snapshot export. Its synchronous Snapshot
method must return a stable, independent snapshot promptly and safely under
concurrent access (the SDK cannot forcibly cancel an arbitrary callback). Set
`Metrics: true` separately when native OTel instruments are needed;
`Traces: true` enables tracing. Disabled providers are local no-ops.

Use `rt.MeterProvider()` and `rt.TracerProvider()` for native SDK instrumentation
and inject them (or pass `rt` directly as an `otel.Provider`) into host observers.
Use `otel.Providers` when adapting caller-owned or test providers to `otel.Provider`,
and `otel.MeterProviderOf` / `otel.TracerProviderOf` / `otel.PropagatorOf` to resolve
providers without touching process-global OTel state. Use `observe.MultiSource` to
combine multiple `observe.Source` instances when scraping or exporting snapshots.
Use `rt.Propagator()` for explicit W3C
Trace Context propagation, and `otel.SpanContextFromTraceContext`,
`otel.TraceContextFromSpanContext`, or `otel.ContextWithTraceContext` to bridge
losslessly between the zero-dependency `observe.TraceContext` and OpenTelemetry
`trace.SpanContext` without touching global state; do not record credentials,
raw payloads or unbounded attributes. Do not instrument the same measurement independently
through both the snapshot source and a native OTel meter.

Record spans using the returned tracer provider. A host may explicitly call
`rt.ForceFlush(ctx)` at a checkpoint; stop producing telemetry and finish
spans before calling `rt.Shutdown(ctx)` with an independent bounded context
during shutdown. The startup context does not replace shutdown ownership.
The default trace sampler is parent-based with root spans sampled; production
hosts should choose their sampling rate explicitly. The SDK has a bounded
trace batch queue (2,048 spans; max batch 512, default 5 s cadence) and native
metric cardinality limit (2,000 per instrument). The root registry limits
its explicitly registered series to `MaxSeries` and its histogram bounds
to `MaxBuckets`; these are not a promise of bounded external attribute sizes.

## Scope

This module normalizes reusable metric and tracing infrastructure. Hosts
continue owning domain event types, policy/audit records, log sinks, readiness
semantics, flow/topology models and security decisions. Domain adapters may
record those events using these providers; they are not moved into FastKit.
OTLP/gRPC export, log export, collector deployment and automatic HTTP or
framework instrumentation are not included.
