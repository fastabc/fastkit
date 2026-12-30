package otel

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/fastabc/fastkit/observe"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// The SDK Producer interface transports already aggregated external metrics
// without registering duplicate OTel instruments or accumulating values again.
const observeScope = "github.com/fastabc/fastkit/observe"

type metricsProducer struct {
	source observe.Source
}

func newProducer(src observe.Source) sdkmetric.Producer {
	return &metricsProducer{source: src}
}

func (p *metricsProducer) Produce(ctx context.Context) ([]metricdata.ScopeMetrics, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.source == nil {
		return nil, fmt.Errorf("observe/otel: missing metrics source")
	}
	if v := reflect.ValueOf(p.source); (v.Kind() == reflect.Pointer || v.Kind() == reflect.Func) && v.IsNil() {
		return nil, fmt.Errorf("observe/otel: missing metrics source")
	}

	samples := p.source.Snapshot()
	now := time.Now().UTC()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := observe.ValidateSnapshot(samples); err != nil {
		return nil, err
	}
	if len(samples) == 0 {
		return nil, nil
	}

	metrics := make([]metricdata.Metrics, 0)
	families := make(map[string]int)
	for _, sample := range samples {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		idx, ok := families[sample.Name]
		if !ok {
			idx = len(metrics)
			families[sample.Name] = idx
			m := metricdata.Metrics{Name: sample.Name, Description: sample.Help}
			switch sample.Kind {
			case observe.CounterKind:
				m.Data = metricdata.Sum[float64]{Temporality: metricdata.CumulativeTemporality, IsMonotonic: true}
			case observe.GaugeKind:
				m.Data = metricdata.Gauge[float64]{}
			case observe.HistogramKind:
				m.Data = metricdata.Histogram[float64]{Temporality: metricdata.CumulativeTemporality}
			}
			metrics = append(metrics, m)
		}

		attrs := metricAttributes(sample.Labels)
		// A custom source may omit StartTime if it is genuinely unknown; do not
		// fabricate a begin timestamp from exporter creation. Exporter recreation
		// must not change the reset semantics of an existing registry.
		start := sample.StartTime.UTC()
		if sample.Kind != observe.GaugeKind && !start.IsZero() &&
			(!start.After(time.Unix(0, 0)) || start.After(now)) {
			return nil, fmt.Errorf("observe/otel: invalid cumulative start time for %q", sample.Name)
		}

		switch data := metrics[idx].Data.(type) {
		case metricdata.Sum[float64]:
			data.DataPoints = append(data.DataPoints, metricdata.DataPoint[float64]{
				Attributes: attrs, StartTime: start, Time: now, Value: sample.Value,
			})
			metrics[idx].Data = data
		case metricdata.Gauge[float64]:
			data.DataPoints = append(data.DataPoints, metricdata.DataPoint[float64]{
				Attributes: attrs, Time: now, Value: sample.Value,
			})
			metrics[idx].Data = data
		case metricdata.Histogram[float64]:
			data.DataPoints = append(data.DataPoints, metricHistogram(sample.Histogram, attrs, start, now))
			metrics[idx].Data = data
		}
	}
	slices.SortFunc(metrics, func(a, b metricdata.Metrics) int { return strings.Compare(a.Name, b.Name) })
	return []metricdata.ScopeMetrics{{Scope: instrumentation.Scope{Name: observeScope}, Metrics: metrics}}, nil
}

func metricAttributes(ls []observe.Label) attribute.Set {
	attrs := make([]attribute.KeyValue, len(ls))
	for i, l := range ls {
		attrs[i] = attribute.String(l.Name, l.Value)
	}
	return attribute.NewSet(attrs...)
}

func metricHistogram(h *observe.HistogramSnapshot, attrs attribute.Set, start, now time.Time) metricdata.HistogramDataPoint[float64] {
	bounds := make([]float64, len(h.Buckets))
	counts := make([]uint64, len(h.Buckets)+1)
	var prior uint64
	for i, b := range h.Buckets {
		if b.UpperBound != 0 {
			bounds[i] = b.UpperBound
		}
		// observe buckets are cumulative across bounds, whereas OTLP uses the
		// exclusive per-bucket population. Subtraction is safe after validation.
		counts[i] = b.Count - prior
		prior = b.Count
	}
	counts[len(h.Buckets)] = h.Count - prior
	return metricdata.HistogramDataPoint[float64]{
		Attributes:   attrs,
		StartTime:    start,
		Time:         now,
		Count:        h.Count,
		Sum:          h.Sum,
		Bounds:       bounds,
		BucketCounts: counts,
	}
}
