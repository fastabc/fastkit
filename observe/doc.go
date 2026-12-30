// Package observe records application metrics in an explicit, in-process registry.
//
// Register counters, gauges and histograms with a bounded set of labels during
// startup. Retain the returned handles for recording events. Each registry is
// independent; importing the package does not install any global collectors.
//
// [Registry.Snapshot] reads the current samples without starting an exporter.
// Histogram counts are uint64. Finite buckets contain cumulative counts;
// Prometheus exposition also emits the implicit +Inf bucket (the total count).
// [PrometheusHandler] exposes a source on a host-provided HTTP mux for
// Prometheus or an OpenTelemetry Collector's Prometheus receiver to scrape.
// [WithLabels] and [ValidateLabels] attach validated constant labels across
// metric sources without mutating underlying snapshots.
//
// [TraceContext] provides zero-dependency W3C Trace Context (version 00)
// parsing, HTTP header extraction/injection, child span derivation, and
// context propagation using only the Go standard library.
//
// The host owns the listener, access controls and shutdown. This package does
// not push OTLP data or run an OpenTelemetry tracing SDK; the independent
// github.com/fastabc/fastkit/observe/otel module supplies that optional SDK
// and lossless bridges between [TraceContext] and OTel SpanContext.
package observe
