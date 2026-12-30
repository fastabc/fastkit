package observe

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
	"testing"
)

type promTestSource []Sample

func (s promTestSource) Snapshot() []Sample { return s }

func TestPrometheusText(t *testing.T) {
	const count uint64 = 9007199254740993 // distinct from its float64 representation
	hist := Sample{
		Name: "duration", Kind: HistogramKind, Help: "two\nlines\\", Labels: []Label{{"zone", "東"}, {"job", "a\\\"\nb"}},
		Histogram: &HistogramSnapshot{Count: count, Sum: -1.5, Buckets: []Bucket{{-0.5, 1}, {20, count}}},
	}
	samples := []Sample{
		{Name: "temperature", Kind: GaugeKind, Value: -4.25},
		{Name: "calls_total", Kind: CounterKind, Labels: []Label{{"node", "b"}}, Value: 3},
		hist,
		{Name: "calls_total", Kind: CounterKind, Labels: []Label{{"node", "a"}}, Value: 2},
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
	if err := WritePrometheus(&out, samples); err != nil || out.String() != want {
		t.Fatalf("exposition: err=%v\n got: %q\nwant: %q", err, out.String(), want)
	}
	if samples[0].Name != "temperature" || !reflect.DeepEqual(samples[2].Labels, []Label{{"zone", "東"}, {"job", "a\\\"\nb"}}) {
		t.Fatal("changed caller's snapshot order")
	}
	slices.Reverse(samples)
	out.Reset()
	if err := WritePrometheus(&out, samples); err != nil || out.String() != want {
		t.Fatalf("order-dependent exposition: %v, %q", err, out.String())
	}
}

func TestPrometheusRegistryNamesAndBounds(t *testing.T) {
	r := NewRegistry()
	for _, tc := range []struct {
		node string
		zero float64
	}{{"a", 0}, {"b", math.Copysign(0, -1)}} {
		if _, err := r.Histogram("service:latency", "", []float64{tc.zero}, Label{"node", tc.node}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := WritePrometheus(&out, r.Snapshot()); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "le=\"0\"") != 2 || strings.Contains(out.String(), "le=\"-0\"") {
		t.Fatal(out.String())
	}
}

func TestPrometheusExternalLimitsAndNegativeZeroBoundary(t *testing.T) {
	h := Sample{Name: "bucketed", Kind: HistogramKind, Histogram: &HistogramSnapshot{Buckets: []Bucket{{UpperBound: math.Copysign(0, -1)}}}}
	var out bytes.Buffer
	if err := WritePrometheus(&out, []Sample{h}); err != nil || !strings.Contains(out.String(), `le="0"`) {
		t.Fatalf("un-normalized external source bounds: %v: %s", err, &out)
	}
	h.Histogram.Buckets = make([]Bucket, MaxBuckets+1)
	for i := range h.Histogram.Buckets {
		h.Histogram.Buckets[i].UpperBound = float64(i)
	}
	for _, tc := range []struct {
		samples []Sample
		why     string
	}{{[]Sample{h}, "buckets"}, {make([]Sample, MaxSeries+1), "series"}} {
		out.Reset()
		err := WritePrometheus(&out, tc.samples)
		if err == nil || !strings.Contains(err.Error(), tc.why) || out.Len() != 0 {
			t.Fatalf("limit %s: got %v, output bytes=%d", tc.why, err, out.Len())
		}
	}
}

func TestPrometheusInvalidSnapshotWritesNothing(t *testing.T) {
	counter := func(n string, labels ...Label) Sample { return Sample{Name: n, Kind: CounterKind, Labels: labels} }
	gauge := func(n string, labels ...Label) Sample { return Sample{Name: n, Kind: GaugeKind, Labels: labels} }
	hist := func(bounds ...Bucket) Sample {
		return Sample{Name: "latency", Kind: HistogramKind, Histogram: &HistogramSnapshot{Count: 2, Buckets: bounds}}
	}
	h1, h2 := hist(Bucket{1, 1}), hist(Bucket{2, 1})
	h1.Labels, h2.Labels = []Label{{"a", "x"}}, []Label{{"a", "y"}}
	f1, f2 := counter("x", Label{"a", "x"}), counter("x", Label{"a", "y"})
	f2.Help = "different"
	invalid := map[string][]Sample{
		"name": {counter("x\ninjected")}, "empty": {counter("")}, "utf8": {counter("x", Label{"l", "\xff"})},
		"help-utf8":       {{Name: "x", Kind: GaugeKind, Help: "\xff"}},
		"label namespace": {gauge("x", Label{"__name__", "z"})}, "label colon": {counter("x", Label{"a:b", "v"})},
		"duplicate label":          {counter("x", Label{"a", "1"}, Label{"a", "2"})},
		"reserved histogram label": {{Name: "x", Kind: HistogramKind, Labels: []Label{{"le", "9"}}, Histogram: &HistogramSnapshot{}}},
		"duplicate series":         {counter("x", Label{"a", "1"}, Label{"b", "2"}), counter("x", Label{"b", "2"}, Label{"a", "1"})},
		"family kind":              {counter("x", Label{"a", "x"}), gauge("x", Label{"a", "y"})},
		"family labels":            {counter("x", Label{"a", "1"}), counter("x", Label{"b", "2"})},
		"family help":              {f1, f2}, "family bounds": {h1, h2},
		"collision bucket": {hist(), counter("latency_bucket")}, "collision sum": {counter("latency_sum"), hist()},
		"collision count": {hist(), counter("latency_count")},
		"counter":         {{Name: "x", Kind: CounterKind, Value: -1}}, "gauge": {{Name: "x", Kind: GaugeKind, Value: math.NaN()}},
		"unknown": {{Name: "x", Kind: Kind("summary")}}, "mixed scalar histogram": {{Name: "x", Kind: CounterKind, Histogram: &HistogramSnapshot{}}},
		"missing histogram": {{Name: "x", Kind: HistogramKind}}, "impossible histogram sum": {{Name: "x", Kind: HistogramKind, Histogram: &HistogramSnapshot{Sum: 1}}},
		"invalid sum":     {{Name: "x", Kind: HistogramKind, Histogram: &HistogramSnapshot{Sum: math.Inf(1)}}},
		"bucket infinity": {hist(Bucket{math.Inf(1), 1})}, "bucket nan": {hist(Bucket{math.NaN(), 1})},
		"bucket bound order": {hist(Bucket{1, 1}, Bucket{1, 1})}, "bucket count order": {hist(Bucket{1, 2}, Bucket{2, 1})},
		"bucket count overflow": {hist(Bucket{1, 3})},
	}
	for name, bad := range invalid {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			if err := WritePrometheus(&out, append([]Sample{gauge("first_valid")}, bad...)); err == nil || out.Len() != 0 {
				t.Fatalf("err=%v; leaked %q", err, out.String())
			}
		})
	}
}

type promTestWriter struct{ err error }

func (w promTestWriter) Write(p []byte) (int, error) { return 0, w.err }

func TestPrometheusWriterErrors(t *testing.T) {
	s := []Sample{{Name: "test", Kind: CounterKind, Labels: []Label{{"s", strings.Repeat("x", 9000)}}}}
	sentinel := errors.New("closed")
	for _, tc := range []struct {
		w    io.Writer
		want error
	}{{promTestWriter{sentinel}, sentinel}, {promTestWriter{}, io.ErrShortWrite}} {
		if err := WritePrometheus(tc.w, s); !errors.Is(err, tc.want) {
			t.Fatalf("got %v, want %v", err, tc.want)
		}
	}
	var nilBuffer *bytes.Buffer
	if err := WritePrometheus(nilBuffer, s); err == nil {
		t.Fatal("nil writer accepted")
	}
}

func TestPrometheusHTTP(t *testing.T) {
	ok := promTestSource{{Name: "x", Kind: GaugeKind, Value: 2}}
	invalid := promTestSource{{Name: "not a metric", Kind: GaugeKind}}
	for _, tc := range []struct {
		source   Source
		method   string
		code     int
		contains string
	}{{ok, "GET", 200, "x 2\n"}, {ok, "HEAD", 200, ""}, {nil, "GET", 500, "invalid metrics snapshot"}, {(*Registry)(nil), "GET", 500, "invalid metrics snapshot"},
		{invalid, "HEAD", 500, ""}, {invalid, "GET", 500, "invalid metrics snapshot"}, {ok, "POST", 405, "method not allowed"},
		{promTestSource(nil), "GET", 200, ""}} {
		rec := httptest.NewRecorder()
		PrometheusHandler(tc.source).ServeHTTP(rec, httptest.NewRequest(tc.method, "/metrics", nil))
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
		s := []Sample{{Name: "metric", Help: help, Kind: GaugeKind, Labels: []Label{{"a", a}, {"b", b}}}}
		var out bytes.Buffer
		err := WritePrometheus(&out, s)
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
