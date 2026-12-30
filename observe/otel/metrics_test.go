package otel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/fastabc/fastkit/observe"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

type metricsTestSource []observe.Sample

func (s metricsTestSource) Snapshot() []observe.Sample { return s }

func TestProducerCumulativeStateAndUnknownStart(t *testing.T) {
	reg := observe.NewRegistry()
	c, err := reg.Counter("calls_total", "calls", observe.Label{Name: "service", Value: "edge"})
	if err != nil {
		t.Fatal(err)
	}
	c.Inc()
	var previousStart time.Time
	ctx := context.Background()

	for i := 1; i <= 2; i++ {
		// Recreating the exporter/producer must preserve process-local
		// cumulative values and the original time of registration.
		scopes, err := newProducer(reg).Produce(ctx)
		if err != nil || len(scopes) != 1 || len(scopes[0].Metrics) != 1 {
			t.Fatalf("missing exported scope: %+v, %v", scopes, err)
		}
		sum := scopes[0].Metrics[0].Data.(metricdata.Sum[float64])
		dp := sum.DataPoints[0]
		if sum.Temporality != metricdata.CumulativeTemporality || !sum.IsMonotonic ||
			dp.Value != float64(i) || dp.StartTime.IsZero() || dp.StartTime.After(dp.Time) {
			t.Fatalf("unexpected sum: %+v", sum)
		}
		if i > 1 && !dp.StartTime.Equal(previousStart) {
			t.Fatal("incorrect restart timestamp")
		}
		previousStart = dp.StartTime
		c.Inc()
	}
	s := metricsTestSource{{Name: "counter", Kind: observe.CounterKind, Value: 42}}
	scopes, err := newProducer(s).Produce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dp := scopes[0].Metrics[0].Data.(metricdata.Sum[float64]).DataPoints[0]
	if !dp.StartTime.IsZero() || dp.Time.IsZero() {
		t.Fatalf("fabricated start or missing timestamp: %+v", dp)
	}
}

func TestProducerInvalidSnapshots(t *testing.T) {
	for _, src := range []observe.Source{
		nil, (*observe.Registry)(nil),
		metricsTestSource{{Name: "x", Kind: observe.CounterKind, Value: -1}},
		metricsTestSource{{Name: "x", Kind: observe.GaugeKind, Labels: []observe.Label{{Name: "a"}, {Name: "a"}}}},
		metricsTestSource{{Name: "x", Kind: observe.CounterKind, StartTime: time.Now().Add(time.Hour)}},
		metricsTestSource{{Name: "x", Kind: observe.CounterKind, StartTime: time.Date(1600, time.January, 1, 0, 0, 0, 0, time.UTC)}},
		metricsTestSource{{Name: "x", Kind: observe.HistogramKind, Histogram: &observe.HistogramSnapshot{Count: 2, Buckets: []observe.Bucket{{UpperBound: 1, Count: 3}}}}},
	} {
		got, err := newProducer(src).Produce(context.Background())
		if err == nil || got != nil {
			t.Fatalf("accepted malformed source %T: %v", src, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := newProducer(nil).Produce(ctx); err != context.Canceled {
		t.Fatalf("canceled collection: %v", err)
	}
}

func TestProducerOTLPProtobuf(t *testing.T) {
	const large uint64 = 9007199254740993
	start := time.Unix(1234, 567)
	labels := []observe.Label{{Name: "role", Value: "网关"}, {Name: "region", Value: "a"}}
	source := metricsTestSource{
		{Name: "requests_total", Help: "request count", Kind: observe.CounterKind, Labels: labels, Value: 7, StartTime: start},
		{Name: "requests_total", Help: "request count", Kind: observe.CounterKind, Labels: []observe.Label{{Name: "region", Value: "b"}, {Name: "role", Value: "网关"}}, Value: 5},
		{Name: "active", Kind: observe.GaugeKind, Value: -2.5},
		{Name: "latency", Kind: observe.HistogramKind, StartTime: start, Histogram: &observe.HistogramSnapshot{
			NonNegative: true, Count: large, Sum: 47.5, Buckets: []observe.Bucket{{UpperBound: 0.1, Count: 2}, {UpperBound: 1, Count: 5}},
		}},
		{Name: "hist_no_bounds", Kind: observe.HistogramKind, Histogram: &observe.HistogramSnapshot{NonNegative: true, Count: 3, Sum: 3}},
	}

	// This endpoint is loopback-only; the official exporter encodes the actual
	// OTLP protobuf instead of a handwritten approximation of the protocol.
	requests := make(chan *collectormetrics.ExportMetricsServiceRequest, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// net/http closes the incoming request body after the handler returns.
		if r.Method != http.MethodPost || r.URL.Path != "/v1/metrics" || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Errorf("unexpected request: %s %s %q", r.Method, r.URL, r.Header.Get("Content-Type"))
			http.Error(w, "bad request", 400)
			return
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var req collectormetrics.ExportMetricsServiceRequest
		if err != nil {
			t.Error(err)
			http.Error(w, "bad body", 400)
			return
		}
		if err = proto.Unmarshal(b, &req); err != nil {
			t.Error(err)
			http.Error(w, "bad protobuf", 400)
			return
		}
		requests <- &req
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	exp, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(server.URL+"/v1/metrics"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := exp.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	reader := sdkmetric.NewManualReader(sdkmetric.WithProducer(newProducer(source)))
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() {
		if err := provider.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()

	for i := 0; i < 2; i++ {
		var data metricdata.ResourceMetrics
		if err = reader.Collect(ctx, &data); err != nil {
			t.Fatal(err)
		}
		// Assert source labels have not been mutated by conversion.
		if source[0].Labels[0].Name != "role" {
			t.Fatal("altered caller label order")
		}
		if err = exp.Export(ctx, &data); err != nil {
			t.Fatal(err)
		}
		select {
		case req := <-requests:
			verifyProducerProtobuf(t, req, start, large, float64(7+i))
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		source[0].Value++
	}
}

func verifyProducerProtobuf(t *testing.T, req *collectormetrics.ExportMetricsServiceRequest, start time.Time, count uint64, expected float64) {
	t.Helper()
	got := make(map[string]*metricspb.Metric)
	for _, rm := range req.ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			if sm.Scope.GetName() != observeScope {
				t.Fatalf("wrong metric scope %q", sm.Scope.GetName())
			}
			for _, m := range sm.Metrics {
				if _, ok := got[m.Name]; ok {
					t.Fatalf("split family %q", m.Name)
				}
				got[m.Name] = m
			}
		}
	}
	if len(got) != 4 {
		t.Fatalf("wrong metrics count: %v", got)
	}
	sum := got["requests_total"].GetSum()
	if sum == nil || !sum.IsMonotonic || sum.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE || len(sum.DataPoints) != 2 {
		t.Fatalf("wrong sum: %v", sum)
	}
	for _, dp := range sum.DataPoints {
		attrs := make(map[string]string)
		for _, a := range dp.Attributes {
			attrs[a.Key] = a.Value.GetStringValue()
		}
		if attrs["role"] != "网关" || dp.TimeUnixNano <= uint64(start.UnixNano()) {
			t.Fatalf("wrong sum data point: %v", dp)
		}
		if attrs["region"] == "a" {
			if dp.StartTimeUnixNano != uint64(start.UnixNano()) || dp.GetAsDouble() != expected {
				t.Fatalf("wrong cumulative counter: %v", dp)
			}
		} else if attrs["region"] != "b" || dp.StartTimeUnixNano != 0 || dp.GetAsDouble() != 5 {
			t.Fatalf("wrong unknown-start counter: %v", dp)
		}
	}
	gauge := got["active"].GetGauge()
	if gauge == nil || len(gauge.DataPoints) != 1 || gauge.DataPoints[0].GetAsDouble() != -2.5 || gauge.DataPoints[0].StartTimeUnixNano != 0 {
		t.Fatalf("wrong gauge: %v", gauge)
	}
	hist := got["latency"].GetHistogram()
	if hist == nil || hist.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE || len(hist.DataPoints) != 1 {
		t.Fatalf("wrong histogram: %v", hist)
	}
	hp := hist.DataPoints[0]
	if hp.Count != count || hp.StartTimeUnixNano != uint64(start.UnixNano()) || hp.GetSum() != 47.5 || !slices.Equal(hp.ExplicitBounds, []float64{0.1, 1}) || !slices.Equal(hp.BucketCounts, []uint64{2, 3, count - 5}) || hp.Min != nil || hp.Max != nil {
		t.Fatalf("wrong histogram point: %v", hp)
	}
	unbounded := got["hist_no_bounds"].GetHistogram().DataPoints[0]
	if len(unbounded.ExplicitBounds) != 0 || !slices.Equal(unbounded.BucketCounts, []uint64{3}) {
		t.Fatalf("wrong implicit +Inf bucket: %v", unbounded)
	}
}

func TestProducerLabelIdentity(t *testing.T) {
	s := metricsTestSource{{Name: "ambiguous", Kind: observe.GaugeKind, Labels: []observe.Label{{Name: "a", Value: "a|b"}, {Name: "b", Value: "c"}}},
		{Name: "ambiguous", Kind: observe.GaugeKind, Labels: []observe.Label{{Name: "a", Value: "a"}, {Name: "b", Value: "b|c"}}}}
	scopes, err := newProducer(s).Produce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dp := scopes[0].Metrics[0].Data.(metricdata.Gauge[float64]).DataPoints
	if len(dp) != 2 || dp[0].Attributes.Equivalent() == dp[1].Attributes.Equivalent() {
		t.Fatal("mashed label identity")
	}
	if v, ok := dp[1].Attributes.Value(attribute.Key("a")); !ok || v.AsString() != "a|b" {
		t.Fatal("incorrect labels")
	}
}
