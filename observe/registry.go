package observe

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// MaxSeries is the maximum number of explicitly registered series per
// registry (each label set counts once, regardless of histogram bucket
// count). An exporter expands one histogram into multiple output series.
// Observations never create series.
const MaxSeries = 65536

// MaxBuckets is the maximum number of explicitly configured finite bucket
// boundaries for one registered histogram, excluding the implicit +Inf.
const MaxBuckets = 256

type metricReader interface{ read(*Sample) }

type metricSeries struct {
	sample Sample
	value  metricReader
}

type family struct {
	nonNegative bool
	kind        Kind
	help        string
	labels      []string
	bounds      []float64
	keys        map[string]struct{}
}

// Registry owns independent metric families. Its zero value is ready for use.
// Register only bounded, known label sets; do not use request or user IDs.
// A Registry must not be copied after first use.
type Registry struct {
	mu       sync.RWMutex
	families map[string]*family
	names    map[string]string // exposed wire name -> owning family
	series   []metricSeries
	budget   cost
}

// NewRegistry returns an empty registry, with no process-global side effects.
func NewRegistry() *Registry { return new(Registry) }

// Counter registers one fixed label set. Re-registering it is an error.
func (r *Registry) Counter(name, help string, labels ...Label) (*Counter, error) {
	c := new(Counter)
	if err := r.register(name, help, CounterKind, labels, nil, c); err != nil {
		return nil, err
	}
	return c, nil
}

// Gauge registers one fixed label set. All members of a family must agree on
// kind, help text and label names.
func (r *Registry) Gauge(name, help string, labels ...Label) (*Gauge, error) {
	g := new(Gauge)
	if err := r.register(name, help, GaugeKind, labels, nil, g); err != nil {
		return nil, err
	}
	return g, nil
}

// Histogram registers a classic histogram with strictly increasing finite
// bounds, shared across its family. Empty bounds retain just count and sum
// (and the implicit +Inf bucket).
func (r *Registry) Histogram(name, help string, bounds []float64, labels ...Label) (*Histogram, error) {
	return r.histogram(name, help, bounds, labels, false)
}

// NonNegativeHistogram registers a histogram restricted to non-negative measurements.
// Its explicit domain allows correct export with a cumulative sum through OTLP.
func (r *Registry) NonNegativeHistogram(name, help string, bounds []float64, labels ...Label) (*Histogram, error) {
	return r.histogram(name, help, bounds, labels, true)
}

func (r *Registry) histogram(name, help string, bounds []float64, labels []Label, nonNegative bool) (*Histogram, error) {
	if len(bounds) > MaxBuckets {
		return nil, fmt.Errorf("observe: %q exceeds the limit of %d histogram bounds", name, MaxBuckets)
	}
	bounds = slices.Clone(bounds)
	for i, v := range bounds {
		if v == 0 {
			bounds[i] = 0 // normalize -0 before exposing or comparing metadata
		}
		if !finite(v) || i > 0 && v <= bounds[i-1] {
			return nil, fmt.Errorf("observe: %q histogram bounds must be finite and strictly increasing", name)
		}
	}
	h := &Histogram{nonNegative: nonNegative, bounds: bounds, bins: make([]uint64, len(bounds))}
	if err := r.register(name, help, HistogramKind, labels, h.bounds, h); err != nil {
		return nil, err
	}
	return h, nil
}

func validIdentifier(s string, allowColon bool) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		valid := c == '_' || allowColon && c == ':' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9'
		if !valid {
			return false
		}
	}
	return true
}

func (r *Registry) register(name, help string, kind Kind, labels []Label, bounds []float64, value metricReader) error {
	cost, err := seriesCost(name, help, labels, len(bounds), kind == HistogramKind)
	if err != nil {
		return err
	}
	h, isHist := value.(*Histogram)
	nonNegative := isHist && h.nonNegative
	if !validIdentifier(name, true) || !utf8.ValidString(help) {
		return fmt.Errorf("observe: invalid metric name or help for %q", name)
	}
	labels = slices.Clone(labels)
	slices.SortFunc(labels, func(a, b Label) int { return strings.Compare(a.Name, b.Name) })
	names := make([]string, len(labels))
	var key []byte
	for i, l := range labels {
		if !validIdentifier(l.Name, false) || strings.HasPrefix(l.Name, "__") || !utf8.ValidString(l.Value) ||
			kind == HistogramKind && l.Name == "le" || i > 0 && labels[i-1].Name == l.Name {
			return fmt.Errorf("observe: invalid, duplicate or reserved label %q in %q", l.Name, name)
		}
		names[i] = l.Name
		// Length-prefix the values: even embedded separators cannot alias.
		key = binary.AppendUvarint(key, uint64(len(l.Value)))
		key = append(key, l.Value...)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.series) >= MaxSeries {
		return fmt.Errorf("observe: registry limit of %d series reached", MaxSeries)
	}
	next := r.budget
	if !next.add(cost) {
		return errBudget
	}
	f := r.families[name]
	if f == nil {
		wire := []string{name}
		if kind == HistogramKind {
			wire = append(wire, name+"_bucket", name+"_sum", name+"_count")
		}
		for _, n := range wire {
			if owner, exists := r.names[n]; exists {
				return fmt.Errorf("observe: %q conflicts with wire name of %q", n, owner)
			}
		}
		if r.families == nil {
			r.families = make(map[string]*family)
			r.names = make(map[string]string)
		}
		f = &family{nonNegative: nonNegative, kind: kind, help: help, labels: names, bounds: bounds, keys: make(map[string]struct{})}
		r.families[name] = f
		for _, n := range wire {
			r.names[n] = name
		}
	} else if f.nonNegative != nonNegative || f.kind != kind || f.help != help || !slices.Equal(f.labels, names) || !slices.Equal(f.bounds, bounds) {
		return fmt.Errorf("observe: conflicting family metadata for %q", name)
	}
	if _, exists := f.keys[string(key)]; exists {
		return fmt.Errorf("observe: duplicate series for %q", name)
	}
	f.keys[string(key)] = struct{}{}
	r.budget = next
	sample := Sample{Name: name, Help: help, Kind: kind, Labels: labels}
	if kind != GaugeKind {
		sample.StartTime = time.Now()
	}
	r.series = append(r.series, metricSeries{sample: sample, value: value})
	return nil
}

// Snapshot returns independent samples sorted by family name and label value.
// Each series is internally consistent; the registry as a whole is not a
// single point-in-time transaction; a histogram is locked only while copied.
func (r *Registry) Snapshot() []Sample {
	r.mu.RLock()
	series := slices.Clone(r.series)
	r.mu.RUnlock()
	out := make([]Sample, len(series))
	for i, s := range series {
		out[i] = s.sample
		out[i].Labels = slices.Clone(s.sample.Labels)
		s.value.read(&out[i])
	}
	slices.SortFunc(out, func(a, b Sample) int {
		if n := strings.Compare(a.Name, b.Name); n != 0 {
			return n
		}
		return slices.CompareFunc(a.Labels, b.Labels, func(x, y Label) int { return strings.Compare(x.Value, y.Value) })
	})
	return out
}
