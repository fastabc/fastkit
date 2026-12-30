package observe

import (
	"errors"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Kind identifies a metric family.
type Kind string

const (
	CounterKind   Kind = "counter"
	GaugeKind     Kind = "gauge"
	HistogramKind Kind = "histogram"
)

// Label associates a fixed dimension with a series.
type Label struct{ Name, Value string }

// Bucket is a finite inclusive upper bound and its cumulative observation count.
type Bucket struct {
	UpperBound float64
	Count      uint64
}

// HistogramSnapshot omits the implicit +Inf bucket; its count is Count.
type HistogramSnapshot struct {
	Count   uint64
	Sum     float64
	Buckets []Bucket
}

// Sample describes one series. Value applies to counters and gauges; Histogram
// is populated only for histograms. StartTime is the beginning of cumulative
// accumulation for counters and histograms; zero means unknown. Gauges do not
// require a start time.
type Sample struct {
	Name, Help string
	Kind       Kind
	Labels     []Label
	Value      float64
	Histogram  *HistogramSnapshot
	StartTime  time.Time
}

// Source exposes caller-owned metric snapshots. No exporter is installed by
// importing this package.
type Source interface{ Snapshot() []Sample }

// SourceFunc adapts a function into a Source. A nil function produces no samples.
type SourceFunc func() []Sample

// Snapshot invokes f, or returns nil when f is nil.
func (f SourceFunc) Snapshot() []Sample {
	if f == nil {
		return nil
	}
	return f()
}

type multiSource []Source

// MultiSource combines multiple sources into a single Source, skipping nil and
// typed-nil entries. Snapshot returns the concatenated samples; duplicate
// series or conflicting family metadata across sources are rejected during
// validation or exposition.
func MultiSource(sources ...Source) Source {
	active := make(multiSource, 0, len(sources))
	for _, src := range sources {
		if !isNilValue(src) {
			active = append(active, src)
		}
	}
	return active
}

func (m multiSource) Snapshot() []Sample {
	if len(m) == 0 {
		return nil
	}
	var out []Sample
	for _, src := range m {
		out = append(out, src.Snapshot()...)
	}
	return out
}

var (
	errCounterValue   = errors.New("observe: counter increment must be finite and non-negative")
	errGaugeValue     = errors.New("observe: gauge value must be finite")
	errHistogramValue = errors.New("observe: histogram observation must be finite")
	errOverflow       = errors.New("observe: metric update would overflow")
)

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// Counter records non-negative increments. Do not copy it after first use.
type Counter struct{ bits atomic.Uint64 }

// Inc adds one. Values are stored as float64 and have its precision limits.
func (c *Counter) Inc() { _ = c.Add(1) }

// Add rejects negative or non-finite increments and leaves the counter
// unchanged if the result would overflow.
func (c *Counter) Add(delta float64) error {
	if !finite(delta) || delta < 0 {
		return errCounterValue
	}
	for {
		old := c.bits.Load()
		next := math.Float64frombits(old) + delta
		if !finite(next) {
			return errOverflow
		}
		if c.bits.CompareAndSwap(old, math.Float64bits(next)) {
			return nil
		}
	}
}

func (c *Counter) read(s *Sample) { s.Value = math.Float64frombits(c.bits.Load()) }

// Gauge holds the most recent finite value. Do not copy it after first use.
type Gauge struct{ bits atomic.Uint64 }

// Value returns the current value.
func (g *Gauge) Value() float64 { return math.Float64frombits(g.bits.Load()) }

// Add atomically increments the gauge by a signed, finite delta and rejects
// results that would overflow, preserving concurrent updates.
func (g *Gauge) Add(delta float64) error {
	if !finite(delta) {
		return errGaugeValue
	}
	for {
		old := g.bits.Load()
		next := math.Float64frombits(old) + delta
		if !finite(next) {
			return errOverflow
		}
		if g.bits.CompareAndSwap(old, math.Float64bits(next)) {
			return nil
		}
	}
}

// Inc adds one.
func (g *Gauge) Inc() { _ = g.Add(1) }

// Dec subtracts one.
func (g *Gauge) Dec() { _ = g.Add(-1) }

// Set replaces the current value.
func (g *Gauge) Set(value float64) error {
	if !finite(value) {
		return errGaugeValue
	}
	g.bits.Store(math.Float64bits(value))
	return nil
}

func (g *Gauge) read(s *Sample) { s.Value = g.Value() }

// Histogram records finite observations into fixed buckets. Do not copy it
// after first use.
type Histogram struct {
	mu     sync.Mutex
	bounds []float64 // immutable
	bins   []uint64  // per-bin (not cumulative) counts
	count  uint64
	sum    float64
}

// Observe records value. Errors (including count/sum overflow) do not alter
// the histogram.
func (h *Histogram) Observe(value float64) error {
	if !finite(value) {
		return errHistogramValue
	}
	i := sort.SearchFloat64s(h.bounds, value)
	h.mu.Lock()
	defer h.mu.Unlock()
	sum := h.sum + value
	if h.count == math.MaxUint64 || !finite(sum) {
		return errOverflow
	}
	h.count++
	h.sum = sum
	if i < len(h.bins) {
		h.bins[i]++
	}
	return nil
}

func (h *Histogram) read(s *Sample) {
	buckets := make([]Bucket, len(h.bounds))
	h.mu.Lock()
	var cumulative uint64
	for i, upper := range h.bounds {
		cumulative += h.bins[i]
		buckets[i] = Bucket{UpperBound: upper, Count: cumulative}
	}
	count, sum := h.count, h.sum
	h.mu.Unlock()
	s.Histogram = &HistogramSnapshot{Count: count, Sum: sum, Buckets: buckets}
}
