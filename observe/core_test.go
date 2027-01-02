package observe

import (
	"math"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestObserveSnapshot(t *testing.T) {
	var r Registry
	before := time.Now()
	labels := []Label{{"zone", "b"}, {"env", "dev"}}
	bounds := []float64{-1, 0, 3}
	h, err := r.Histogram("latency", "seconds", bounds, labels...)
	if err != nil {
		t.Fatal(err)
	}
	labels[0].Value, bounds[0] = "changed", 900
	h2, err := r.Histogram("latency", "seconds", []float64{-1, 0, 3}, Label{"env", "dev"}, Label{"zone", "a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h2.Observe(10); err != nil {
		t.Fatal(err)
	}
	for _, v := range []float64{-2, -1, 0, 1, 3, 10} {
		if err := h.Observe(v); err != nil {
			t.Fatal(err)
		}
	}
	c, err := r.Counter("queue:items_total", "")
	if err != nil {
		t.Fatal(err)
	}
	c.Inc()
	if err := c.Add(1.5); err != nil {
		t.Fatal(err)
	}
	g, err := r.Gauge("active", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Set(-2.25); err != nil {
		t.Fatal(err)
	}
	want := []Sample{
		{Name: "active", Kind: GaugeKind, Value: -2.25},
		{Name: "latency", Help: "seconds", Kind: HistogramKind, Labels: []Label{{"env", "dev"}, {"zone", "a"}}, Histogram: &HistogramSnapshot{Count: 1, Sum: 10, Buckets: []Bucket{{-1, 0}, {0, 0}, {3, 0}}}},
		{Name: "latency", Help: "seconds", Kind: HistogramKind, Labels: []Label{{"env", "dev"}, {"zone", "b"}}, Histogram: &HistogramSnapshot{Count: 6, Sum: 11, Buckets: []Bucket{{-1, 2}, {0, 3}, {3, 5}}}},
		{Name: "queue:items_total", Kind: CounterKind, Value: 2.5},
	}
	got := r.Snapshot()
	for i := range got {
		if got[i].Kind == GaugeKind {
			if !got[i].StartTime.IsZero() {
				t.Fatal("gauge has cumulative start time")
			}
			continue
		}
		if got[i].StartTime.Before(before) || got[i].StartTime.After(time.Now()) {
			t.Fatal("invalid cumulative registration time")
		}
		want[i].StartTime = got[i].StartTime
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, histograms %+v / %+v", got, got[1].Histogram, got[2].Histogram)
	}
	got[1].Histogram.Buckets[0] = Bucket{1, 99}
	got[2].Histogram.Sum = 99
	got[1].Labels[0] = Label{"changed", "changed"}
	got[0].Name = "changed"
	if !reflect.DeepEqual(r.Snapshot(), want) {
		t.Fatal("mutating a snapshot changed the registry")
	}
}

func TestObserveRegistration(t *testing.T) {
	r := NewRegistry()
	for _, name := range []string{"", "9times", "has-dash", "a.b", "中文"} {
		if _, err := r.Gauge(name, ""); err == nil {
			t.Fatalf("accepted name %q", name)
		}
	}
	if _, err := r.Gauge("ok", string([]byte{0xff})); err == nil {
		t.Fatal("accepted non-UTF8 help text")
	}
	for _, ls := range [][]Label{{{"__reserved", "x"}}, {{"a:b", "x"}}, {{"a", "1"}, {"a", "2"}}, {{"a", string([]byte{0xff})}}} {
		if _, err := r.Counter("requests", "", ls...); err == nil {
			t.Fatalf("accepted labels %+v", ls)
		}
	}
	if _, err := r.Histogram("wait", "", nil, Label{"le", "v"}); err == nil {
		t.Fatal("accepted le label")
	}
	for _, bounds := range [][]float64{{2, 1}, {1, 1}, {math.Inf(1)}, {math.NaN()}} {
		if _, err := r.Histogram("wait", "", bounds); err == nil {
			t.Fatalf("accepted bounds %v", bounds)
		}
	}
	if _, err := r.Histogram("wait", "", nil, Label{"a", "a|b"}, Label{"b", "c"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Histogram("wait", "", nil, Label{"b", "b|c"}, Label{"a", "a"}); err != nil {
		t.Fatalf("ambiguous internal label key: %v", err)
	}
	for _, tc := range []struct {
		help   string
		bounds []float64
		labels []Label
	}{
		{"", nil, []Label{{"b", "c"}, {"a", "a|b"}}}, // same label set in another order
		{"other", nil, []Label{{"a", ""}, {"b", ""}}},
		{"", nil, []Label{{"new", ""}, {"b", ""}}},
		{"", []float64{1}, []Label{{"a", ""}, {"b", ""}}},
	} {
		if _, err := r.Histogram("wait", tc.help, tc.bounds, tc.labels...); err == nil {
			t.Fatalf("accepted duplicate/conflict: %+v", tc)
		}
	}
	if _, err := r.Counter("wait", ""); err == nil {
		t.Fatal("accepted conflicting family kind")
	}
	for _, suffix := range []string{"_sum", "_bucket", "_count"} {
		if _, err := r.Gauge("wait"+suffix, ""); err == nil {
			t.Fatalf("accepted reserved suffix %s", suffix)
		}
		other := NewRegistry()
		if _, err := other.Gauge("latency"+suffix, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := other.Histogram("latency", "", nil); err == nil {
			t.Fatalf("accepted collision with already-registered %s", suffix)
		}
		if _, err := other.Gauge("latency", ""); err != nil {
			t.Fatalf("failed registration retained a name: %v", err)
		}
	}
}

func TestObserveRejectedUpdatesAreAtomic(t *testing.T) {
	r := NewRegistry()
	c, _ := r.Counter("counter", "")
	g, _ := r.Gauge("gauge", "")
	h, _ := r.Histogram("hist", "", []float64{1})
	if err := c.Add(math.MaxFloat64); err != nil {
		t.Fatal(err)
	}
	if err := g.Set(-42); err != nil {
		t.Fatal(err)
	}
	if err := h.Observe(math.MaxFloat64); err != nil {
		t.Fatal(err)
	}
	want := r.Snapshot()
	for _, bad := range []float64{math.Inf(-1), math.Inf(1), math.NaN()} {
		if c.Add(bad) == nil || g.Set(bad) == nil || h.Observe(bad) == nil {
			t.Fatalf("accepted nonfinite update: %v", bad)
		}
	}
	if c.Add(-1) == nil || c.Add(math.MaxFloat64) == nil || h.Observe(math.MaxFloat64) == nil {
		t.Fatal("accepted invalid delta or overflow")
	}
	if !reflect.DeepEqual(want, r.Snapshot()) {
		t.Fatal("error mutated previously visible values")
	}
	h.count = math.MaxUint64 // seed the unreachable count limit
	if h.Observe(1) == nil || h.count != math.MaxUint64 || h.bins[0] != 0 {
		t.Fatal("count overflow was not rejected atomically")
	}
}

func TestObserveConcurrentRegistrationUpdateSnapshot(t *testing.T) {
	r := NewRegistry()
	h, _ := r.Histogram("dur", "", []float64{0, 1, 2})
	c, _ := r.Counter("events", "")
	g, _ := r.Gauge("g", "")
	const n = 8
	const updates = 1000
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.Gauge("src", "", Label{"worker", strconv.Itoa(i)})
			if err != nil {
				t.Error(err)
				return
			}
			for k := range updates {
				c.Inc()
				if h.Observe(1) != nil || g.Set(float64(i)) != nil {
					t.Error("update failed")
					return
				}
				if k%25 == 0 {
					s := r.Snapshot()[0].Histogram
					if s.Sum != float64(s.Count) || s.Buckets[0].Count != 0 || s.Buckets[1].Count != s.Count || s.Buckets[2].Count != s.Count {
						t.Error("torn histogram snapshot")
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	got := r.Snapshot()
	if len(got) != 3+n || got[0].Histogram.Count != n*updates || got[1].Value != n*updates {
		t.Fatalf("lost updates: histogram=%+v counter=%g size=%d", got[0].Histogram, got[1].Value, len(got))
	}
}

func TestObserveHistogramBoundaryLimitAndSignedZero(t *testing.T) {
	r := NewRegistry()
	bounds := make([]float64, MaxBuckets)
	for i := range bounds {
		bounds[i] = float64(i)
	}
	bounds[0] = math.Copysign(0, -1)
	h, err := r.Histogram("limited", "", bounds)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Observe(0); err != nil {
		t.Fatal(err)
	}
	got := r.Snapshot()[0].Histogram.Buckets
	if len(got) != MaxBuckets || math.Signbit(got[0].UpperBound) || got[0].Count != 1 || !math.Signbit(bounds[0]) {
		t.Fatalf("zero-bound normalization failed: %+v", got[0])
	}
	if _, err := r.Histogram("oversized", "", append(bounds, float64(MaxBuckets))); err == nil {
		t.Fatal("accepted too many explicit buckets")
	}
}

func TestObserveSeriesLimit(t *testing.T) {
	// Seed the already registered count to exercise the boundary cheaply;
	// on reaching the limit the registry must reject every kind of new series.
	r := &Registry{series: make([]metricSeries, MaxSeries-1, MaxSeries)}
	if _, err := r.Gauge("last", "", Label{"zone", "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Gauge("last", "", Label{"zone", "b"}); err == nil {
		t.Fatal("registered label set beyond limit")
	}
	if _, err := r.Counter("overflow", ""); err == nil {
		t.Fatal("registered family beyond limit")
	}
}

func TestSourceFuncAndMultiSource(t *testing.T) {
	var nilFn SourceFunc
	if got := nilFn.Snapshot(); got != nil {
		t.Fatalf("nil SourceFunc returned %+v", got)
	}
	r := NewRegistry()
	c, err := r.Counter("jobs_total", "Total jobs.")
	if err != nil {
		t.Fatal(err)
	}
	c.Inc()
	var nilReg *Registry
	dyn := SourceFunc(func() []Sample {
		return []Sample{{Name: "ready", Help: "Readiness.", Kind: GaugeKind, Value: 1}}
	})
	src := MultiSource(nil, nilReg, nilFn, r, dyn)
	samples := src.Snapshot()
	if len(samples) != 2 {
		t.Fatalf("MultiSource returned %d samples, want 2: %+v", len(samples), samples)
	}
	if err := ValidateSnapshot(samples); err != nil {
		t.Fatalf("ValidateSnapshot(MultiSource): %v", err)
	}
	if empty := MultiSource(nil, nilReg, nilFn).Snapshot(); empty != nil {
		t.Fatalf("empty MultiSource returned %+v", empty)
	}
}

func BenchmarkObserveUpdates(b *testing.B) {
	r := NewRegistry()
	c, _ := r.Counter("events_total", "")
	h, _ := r.Histogram("latency", "", []float64{.001, .01, .1, 1, 10, 100})
	b.Run("CounterAdd", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = c.Add(1)
		}
	})
	b.Run("HistogramObserve", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = h.Observe(.25)
		}
	})
}

func TestGaugeAtomicAdd(t *testing.T) {
	var g Gauge
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Go(func() {
			for j := 0; j < 1000; j++ {
				g.Inc()
				g.Dec()
				if err := g.Add(-0.5); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if got := g.Value(); got != -8000 {
		t.Fatalf("concurrent gauge: got %v", got)
	}
	if g.Set(math.MaxFloat64) != nil || g.Add(math.MaxFloat64) == nil || g.Add(math.NaN()) == nil || g.Value() != math.MaxFloat64 {
		t.Fatal("invalid update changed gauge")
	}
}
