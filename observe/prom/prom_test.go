package prom

import (
	"bytes"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fastabc/fastkit/observe"
)

type promTestSource []observe.Sample

func (s promTestSource) Snapshot() []observe.Sample { return s }

func TestPrometheusText(t *testing.T) {
	const count uint64 = 9007199254740993 // distinct from its float64 representation
	hist := observe.Sample{
		Name: "duration", Kind: observe.HistogramKind, Help: "two\nlines\\", Labels: []observe.Label{{Name: "zone", Value: "東"}, {Name: "job", Value: "a\\\"\nb"}},
		Histogram: &observe.HistogramSnapshot{Count: count, Sum: -1.5, Buckets: []observe.Bucket{{UpperBound: -0.5, Count: 1}, {UpperBound: 20, Count: count}}},
	}
	samples := []observe.Sample{
		{Name: "temperature", Kind: observe.GaugeKind, Value: -4.25},
		{Name: "calls_total", Kind: observe.CounterKind, Labels: []observe.Label{{Name: "node", Value: "b"}}, Value: 3},
		hist,
		{Name: "calls_total", Kind: observe.CounterKind, Labels: []observe.Label{{Name: "node", Value: "a"}}, Value: 2},
	}
	want := "# TYPE calls_total counter\n" +
		"calls_total{node=\"a\"} 2\n" +
		"calls_total{node=\"b\"} 3\n" +
		"# HELP duration two\\nlines\\\\\n" +
		"# TYPE duration histogram\n" +
		"duration_bucket{job=\"a\\\\\\\"\\nb\",zone=\"東\",le=\"-0.5\"} 1\n" +
		"duration_bucket{job=\"a\\\\\\\"\\nb\",zone=\"東\",le=\"20\"} 9007199254740993\n" +
		"duration_bucket{job=\"a\\\\\\\"\\nb\",zone=\"東\",le=\"+Inf\"} 9007199254740993\n" +
		"duration_sum{job=\"a\\\\\\\"\\nb\",zone=\"東\"} -1.5\n" +
		"duration_count{job=\"a\\\\\\\"\\nb\",zone=\"東\"} 9007199254740993\n" +
		"# TYPE temperature gauge\n" +
		"temperature -4.25\n"
	var out bytes.Buffer
	if err := Write(&out, samples); err != nil || out.String() != want {
		t.Fatalf("exposition: err=%v\n got: %q\nwant: %q", err, out.String(), want)
	}
	if samples[0].Name != "temperature" || !reflect.DeepEqual(samples[2].Labels, []observe.Label{{Name: "zone", Value: "東"}, {Name: "job", Value: "a\\\"\nb"}}) {
		t.Fatal("changed caller's snapshot order")
	}
	slices.Reverse(samples)
	out.Reset()
	if err := Write(&out, samples); err != nil || out.String() != want {
		t.Fatalf("order-dependent exposition: %v, %q", err, out.String())
	}
}

func TestPrometheusRegistryNamesAndBounds(t *testing.T) {
	r := observe.NewRegistry()
	for _, tc := range []struct {
		node string
		zero float64
	}{{"a", 0}, {"b", math.Copysign(0, -1)}} {
		if _, err := r.Histogram("service:latency", "", []float64{tc.zero}, observe.Label{Name: "node", Value: tc.node}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := Write(&out, r.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "le=\"0\"") != 2 || strings.Contains(out.String(), "le=\"-0\"") {
		t.Fatal(out.String())
	}
}

func TestPrometheusExternalLimitsAndNegativeZeroBoundary(t *testing.T) {
	h := observe.Sample{Name: "bucketed", Kind: observe.HistogramKind, Histogram: &observe.HistogramSnapshot{Buckets: []observe.Bucket{{UpperBound: math.Copysign(0, -1)}}}}
	var out bytes.Buffer
	if err := Write(&out, []observe.Sample{h}); err != nil || !strings.Contains(out.String(), `le="0"`) {
		t.Fatalf("un-normalized external source bounds: %v: %s", err, &out)
	}
	h.Histogram.Buckets = make([]observe.Bucket, observe.MaxBuckets+1)
	for i := range h.Histogram.Buckets {
		h.Histogram.Buckets[i].UpperBound = float64(i)
	}
	for _, tc := range []struct {
		samples []observe.Sample
		why     string
	}{{[]observe.Sample{h}, "buckets"}, {make([]observe.Sample, observe.MaxSeries+1), "series"}} {
		out.Reset()
		err := Write(&out, tc.samples)
		if err == nil || !strings.Contains(err.Error(), tc.why) || out.Len() != 0 {
			t.Fatalf("limit %s: got %v, output bytes=%d", tc.why, err, out.Len())
		}
	}
}

func TestPrometheusInvalidSnapshotWritesNothing(t *testing.T) {
	counter := func(n string, labels ...observe.Label) observe.Sample {
		return observe.Sample{Name: n, Kind: observe.CounterKind, Labels: labels}
	}
	gauge := func(n string, labels ...observe.Label) observe.Sample {
		return observe.Sample{Name: n, Kind: observe.GaugeKind, Labels: labels}
	}
	hist := func(bounds ...observe.Bucket) observe.Sample {
		return observe.Sample{Name: "latency", Kind: observe.HistogramKind, Histogram: &observe.HistogramSnapshot{Count: 2, Buckets: bounds}}
	}
	h1, h2 := hist(observe.Bucket{UpperBound: 1, Count: 1}), hist(observe.Bucket{UpperBound: 2, Count: 1})
	h1.Labels, h2.Labels = []observe.Label{{Name: "a", Value: "x"}}, []observe.Label{{Name: "a", Value: "y"}}
	f1, f2 := counter("x", observe.Label{Name: "a", Value: "x"}), counter("x", observe.Label{Name: "a", Value: "y"})
	f2.Help = "different"
	invalid := map[string][]observe.Sample{
		"name": {counter("x\ninjected")}, "empty": {counter("")}, "utf8": {counter("x", observe.Label{Name: "l", Value: "\xff"})},
		"help-utf8":       {{Name: "x", Kind: observe.GaugeKind, Help: "\xff"}},
		"label namespace": {gauge("x", observe.Label{Name: "__name__", Value: "z"})}, "label colon": {counter("x", observe.Label{Name: "a:b", Value: "v"})},
		"duplicate label":          {counter("x", observe.Label{Name: "a", Value: "1"}, observe.Label{Name: "a", Value: "2"})},
		"reserved histogram label": {{Name: "x", Kind: observe.HistogramKind, Labels: []observe.Label{{Name: "le", Value: "9"}}, Histogram: &observe.HistogramSnapshot{}}},
		"duplicate series":         {counter("x", observe.Label{Name: "a", Value: "1"}, observe.Label{Name: "b", Value: "2"}), counter("x", observe.Label{Name: "b", Value: "2"}, observe.Label{Name: "a", Value: "1"})},
		"family kind":              {counter("x", observe.Label{Name: "a", Value: "x"}), gauge("x", observe.Label{Name: "a", Value: "y"})},
		"family labels":            {counter("x", observe.Label{Name: "a", Value: "1"}), counter("x", observe.Label{Name: "b", Value: "2"})},
		"family help":              {f1, f2}, "family bounds": {h1, h2},
		"collision bucket": {hist(), counter("latency_bucket")}, "collision sum": {counter("latency_sum"), hist()},
		"collision count": {hist(), counter("latency_count")},
		"counter":         {{Name: "x", Kind: observe.CounterKind, Value: -1}}, "gauge": {{Name: "x", Kind: observe.GaugeKind, Value: math.NaN()}},
		"unknown": {{Name: "x", Kind: observe.Kind("summary")}}, "mixed scalar histogram": {{Name: "x", Kind: observe.CounterKind, Histogram: &observe.HistogramSnapshot{}}},
		"missing histogram": {{Name: "x", Kind: observe.HistogramKind}}, "impossible histogram sum": {{Name: "x", Kind: observe.HistogramKind, Histogram: &observe.HistogramSnapshot{Sum: 1}}},
		"invalid sum":     {{Name: "x", Kind: observe.HistogramKind, Histogram: &observe.HistogramSnapshot{Sum: math.Inf(1)}}},
		"bucket infinity": {hist(observe.Bucket{UpperBound: math.Inf(1), Count: 1})}, "bucket nan": {hist(observe.Bucket{UpperBound: math.NaN(), Count: 1})},
		"bucket bound order": {hist(observe.Bucket{UpperBound: 1, Count: 1}, observe.Bucket{UpperBound: 1, Count: 1})}, "bucket count order": {hist(observe.Bucket{UpperBound: 1, Count: 2}, observe.Bucket{UpperBound: 2, Count: 1})},
		"bucket count overflow": {hist(observe.Bucket{UpperBound: 1, Count: 3})},
	}
	for name, bad := range invalid {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if err := Write(&out, append([]observe.Sample{gauge("first_valid")}, bad...)); err == nil || out.Len() != 0 {
				t.Fatalf("err=%v; leaked %q", err, out.String())
			}
		})
	}
}

type promTestWriter struct{ err error }

func (w promTestWriter) Write(p []byte) (int, error) { return 0, w.err }

func TestPrometheusWriterErrors(t *testing.T) {
	s := []observe.Sample{{Name: "test", Kind: observe.CounterKind, Labels: []observe.Label{{Name: "s", Value: strings.Repeat("x", 3000)}, {Name: "t", Value: strings.Repeat("y", 3000)}}}}
	sentinel := errors.New("closed")
	for _, tc := range []struct {
		w    io.Writer
		want error
	}{{promTestWriter{sentinel}, sentinel}, {promTestWriter{}, io.ErrShortWrite}} {
		if err := Write(tc.w, s); !errors.Is(err, tc.want) {
			t.Fatalf("got %v, want %v", err, tc.want)
		}
	}
	var nilBuffer *bytes.Buffer
	if err := Write(nilBuffer, s); err == nil {
		t.Fatal("nil writer accepted")
	}
}

func TestPrometheusHTTP(t *testing.T) {
	ok := promTestSource{{Name: "x", Kind: observe.GaugeKind, Value: 2}}
	invalid := promTestSource{{Name: "not a metric", Kind: observe.GaugeKind}}
	for _, tc := range []struct {
		source   observe.Source
		method   string
		code     int
		contains string
	}{{ok, "GET", 200, "x 2\n"}, {ok, "HEAD", 200, ""}, {nil, "GET", 500, "invalid metrics snapshot"}, {(*observe.Registry)(nil), "GET", 500, "invalid metrics snapshot"},
		{invalid, "HEAD", 500, ""}, {invalid, "GET", 500, "invalid metrics snapshot"}, {ok, "POST", 405, "method not allowed"},
		{promTestSource(nil), "GET", 500, "invalid metrics snapshot\n"}, {promTestSource{}, "GET", 200, ""}} {
		rec := httptest.NewRecorder()
		Handler(tc.source).ServeHTTP(rec, httptest.NewRequest(tc.method, "/metrics", nil))
		if rec.Code != tc.code || ((tc.contains == "") != (rec.Body.Len() == 0)) || !strings.Contains(rec.Body.String(), tc.contains) {
			t.Fatalf("%s: got %d %q", tc.method, rec.Code, rec.Body.String())
		}
		if tc.code == 200 && rec.Header().Get("Content-Type") != promContentType {
			t.Fatalf("missing format: %v", rec.Header())
		}
		if tc.code == http.StatusMethodNotAllowed && rec.Header().Get("Allow") != "GET, HEAD" {
			t.Fatalf("missing methods: %v", rec.Header())
		}
	}
}

func FuzzPrometheusTextEscaping(f *testing.F) {
	f.Add("a", "x\\n", "\n# TYPE bad untyped\n")
	f.Add("货币", "\"z\\\"\n", "\xff")
	f.Fuzz(func(t *testing.T, a, b, help string) {
		if len(a)+len(b)+len(help) > 8192 {
			t.Skip()
		}
		s := []observe.Sample{{Name: "metric", Help: help, Kind: observe.GaugeKind, Labels: []observe.Label{{Name: "a", Value: a}, {Name: "b", Value: b}}}}
		var out bytes.Buffer
		err := Write(&out, s)
		if err != nil {
			if out.Len() != 0 {
				t.Fatal("partial invalid output")
			}
			return
		}
		want := 2
		if help != "" {
			want++
		}
		if strings.Count(out.String(), "\n") != want {
			t.Fatal("injected line")
		}
	})
}

func TestFullScrapeCapacityDoesNotInvokeAnotherSource(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	handler := Handler(observe.SourceFunc(func() []observe.Sample { entered <- struct{}{}; <-release; return nil }))
	var wg sync.WaitGroup
	defer func() { close(release); wg.Wait() }()
	for range 4 {
		wg.Go(func() { handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil)) })
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("scrape not admitted")
		}
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, "/", nil))
		if w.Code != http.StatusServiceUnavailable || method == http.MethodHead && w.Body.Len() != 0 {
			t.Fatalf("%s returned %d: %q", method, w.Code, w.Body.String())
		}
	}
}
