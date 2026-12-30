// Package observe records application metrics in an explicit, in-process registry.
//
// Register counters, gauges and histograms with a bounded set of labels during
// startup. Retain the returned handles for recording events. Each registry is
// independent; importing the package does not install any global collectors.
//
// [Registry.Snapshot] reads the current samples without starting an exporter.
// Histogram counts are uint64. Finite buckets contain cumulative counts;
// Prometheus exposition also emits the implicit +Inf bucket (the total count).
// The prom leaf package exposes the text format and an explicit HTTP handler;
// the trace leaf package provides W3C Trace Context Level 1 propagation.
// Importing the metric core does not link net/http or an OpenTelemetry SDK.
// The optional observe/otel module supplies OTLP/HTTP pipelines. Hosts own
// listeners, authentication, sampling and shutdown.
package observe
