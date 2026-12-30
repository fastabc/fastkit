package otel

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fastabc/fastkit/observe"
	fktrace "github.com/fastabc/fastkit/observe/trace"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	oteltrace "go.opentelemetry.io/otel/trace"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func TestFinalSpanDeliveryErrorIsPrivate(t *testing.T) {
	for _, status := range []int{400, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "private collector diagnostic", status) }))
			defer srv.Close()
			r, e := New(context.Background(), Config{ServiceName: "sample", Endpoint: srv.URL, Traces: true, Timeout: 100 * time.Millisecond})
			if e != nil {
				t.Fatal(e)
			}
			_, s := r.TracerProvider().Tracer("test").Start(context.Background(), "last")
			s.End()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			e = r.Shutdown(ctx)
			if !errors.Is(e, errTraceDelivery) || strings.Contains(e.Error(), "private collector") || strings.Contains(e.Error(), srv.URL) {
				t.Fatal(e)
			}
		})
	}
}

type heldTransport func(*http.Request) (*http.Response, error)

func (t heldTransport) RoundTrip(r *http.Request) (*http.Response, error) { return t(r) }
func TestCancelledShutdownWaiterDoesNotPoisonTerminalResult(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	rt := heldTransport(func(r *http.Request) (*http.Response, error) {
		close(entered)
		<-release
		return &http.Response{StatusCode: 200, Status: "200 OK", Header: http.Header{"Content-Type": {"application/x-protobuf"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
	r, e := New(context.Background(), Config{ServiceName: "sample", Endpoint: "https://collector.invalid", HTTPClient: &http.Client{Transport: rt}, Traces: true, Timeout: time.Second})
	if e != nil {
		t.Fatal(e)
	}
	_, s := r.TracerProvider().Tracer("test").Start(context.Background(), "last")
	s.End()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- r.Shutdown(ctx) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("no export")
	}
	cancel()
	if e := <-first; !errors.Is(e, context.Canceled) {
		close(release)
		t.Fatal(e)
	}
	next := make(chan error, 1)
	go func() { next <- r.Shutdown(context.Background()) }()
	select {
	case e := <-next:
		close(release)
		t.Fatalf("returned before export: %v", e)
	case <-time.After(10 * time.Millisecond):
	}
	close(release)
	select {
	case e := <-next:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("did not finish owned shutdown")
	}
}

func TestExternalHistogramDomainAndBatchSize(t *testing.T) {
	for _, sum := range []float64{-10, 10} {
		s := metricsTestSource{{Name: "sample", Kind: observe.HistogramKind, Histogram: &observe.HistogramSnapshot{Count: 2, Sum: sum}}}
		if _, e := newProducer(s).Produce(context.Background()); e == nil {
			t.Fatal("signed/unknown history exported", sum)
		}
	}
	var batches, total atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, e := io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
		}
		var msg collectormetrics.ExportMetricsServiceRequest
		if e = proto.Unmarshal(body, &msg); e != nil {
			t.Error(e)
		}
		n := 0
		for _, rst := range msg.ResourceMetrics {
			for _, sc := range rst.ScopeMetrics {
				for _, m := range sc.Metrics {
					n += len(m.GetGauge().GetDataPoints())
				}
			}
		}
		if n < 1 || n > 1024 {
			t.Errorf("batch size %d", n)
		}
		total.Add(int32(n))
		batches.Add(1)
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer srv.Close()
	s := make(metricsTestSource, 2050)
	for i := range s {
		s[i] = observe.Sample{Name: "g", Kind: observe.GaugeKind, Labels: []observe.Label{{Name: "idx", Value: strconv.Itoa(i)}}}
	}
	r, e := New(context.Background(), Config{Endpoint: srv.URL, ServiceName: "p", Source: s, Interval: time.Hour})
	if e != nil {
		t.Fatal(e)
	}
	if e = r.Shutdown(testContext(t)); e != nil {
		t.Fatal(e)
	}
	if batches.Load() != 3 || total.Load() != 2050 {
		t.Fatal(batches.Load(), total.Load())
	}
}

func TestActiveChildAndLongVendorState(t *testing.T) {
	raw := "a=" + strings.Repeat("v", 225) + ",b=" + strings.Repeat("v", 225) + ",c=" + strings.Repeat("v", 215)
	state, e := oteltrace.ParseTraceState(raw)
	if e != nil {
		t.Fatal(e)
	}
	root := fktrace.New().WithSampled(true)
	if fktrace.New().IsSampled() || root.IsRemote() {
		t.Fatal("implicit remote/sampled")
	}
	sc := SpanContextFromTraceContext(root).WithTraceState(state)
	tc, ok := TraceContextFromSpanContext(sc)
	if !ok || tc.TraceID() != root.TraceID() || tc.SpanID() != root.SpanID() || tc.TraceState() != "" || tc.IsRemote() {
		t.Fatal(tc)
	}
	ctx := ContextWithTraceContext(context.Background(), tc.WithRemote(true))
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	child, span := tp.Tracer("test").Start(ctx, "child")
	defer span.End()
	now, ok := CurrentTraceContext(child)
	if !ok || now.IsRemote() || now.SpanIDBytes() != [8]byte(span.SpanContext().SpanID()) || now.TraceID() != tc.TraceID() {
		t.Fatal(now)
	}
}

func TestRejectedSourceRemainsObservableAtShutdown(t *testing.T) {
	var valid atomic.Bool
	src := observe.SourceFunc(func() []observe.Sample {
		if valid.Load() {
			return nil
		}
		return []observe.Sample{{Name: "signed_histogram", Kind: observe.HistogramKind, Histogram: &observe.HistogramSnapshot{Count: 1, Sum: 7}}}
	})
	r, e := New(context.Background(), Config{Endpoint: "http://127.0.0.1:1", ServiceName: "test", Source: src, Interval: time.Hour})
	if e != nil {
		t.Fatal(e)
	}
	if e = r.ForceFlush(testContext(t)); !errors.Is(e, errHistogramDomain) {
		t.Fatalf("flush: %v", e)
	}
	valid.Store(true)
	if e = r.Shutdown(testContext(t)); !errors.Is(e, errHistogramDomain) {
		t.Fatalf("shutdown: %v", e)
	}
}
