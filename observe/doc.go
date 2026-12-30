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
// The host owns the listener, access controls and shutdown. This package does
// not push OTLP data or provide distributed tracing; the independent
// github.com/fastabc/fastkit/observe/otel module supplies that optional SDK.
package observe
