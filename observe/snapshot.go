package observe

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

// ValidateSnapshot checks the shared metric model, family metadata, unique
// series and wire-name collisions. The snapshot is neither rendered nor
// mutated. Custom sources obey the same MaxSeries and MaxBuckets as Registry.
func ValidateSnapshot(samples []Sample) error {
	_, err := Prepare(samples)
	return err
}

// Prepare validates the complete snapshot and returns samples in canonical order.
// Its label and bucket slices are independent of the input. Limits are checked
// before cloning or expanding samples; a Source must bound its own allocation.
func Prepare(samples []Sample) ([]Sample, error) {
	if len(samples) > MaxSeries {
		return nil, fmt.Errorf("observe: snapshot exceeds %d series", MaxSeries)
	}
	var total cost
	for _, s := range samples {
		if s.Kind == rejectedKind {
			return nil, errBudget
		}
		n := 0
		if s.Histogram != nil {
			n = len(s.Histogram.Buckets)
		}
		unit, err := seriesCost(s.Name, s.Help, s.Labels, n, s.Kind == HistogramKind)
		if err != nil {
			return nil, err
		}
		if !total.add(unit) {
			return nil, errBudget
		}
	}
	names := make(map[string]struct{})
	out := slices.Clone(samples)
	for i := range out {
		s := &out[i]
		if !validIdentifier(s.Name, true) || !utf8.ValidString(s.Help) {
			return nil, errors.New("observe: invalid metric name or help")
		}
		s.Labels = slices.Clone(s.Labels)
		slices.SortFunc(s.Labels, func(a, b Label) int { return cmp.Compare(a.Name, b.Name) })
		for i, l := range s.Labels {
			if !validIdentifier(l.Name, false) || strings.HasPrefix(l.Name, "__") || !utf8.ValidString(l.Value) ||
				(i > 0 && l.Name == s.Labels[i-1].Name) || (s.Kind == HistogramKind && l.Name == "le") {
				return nil, fmt.Errorf("observe: invalid or duplicate label for %q", s.Name)
			}
		}
		if err := validateSample(*s); err != nil {
			return nil, fmt.Errorf("observe: metric %q: %w", s.Name, err)
		}
		if s.Histogram != nil {
			h := *s.Histogram
			h.Buckets = slices.Clone(h.Buckets)
			s.Histogram = &h
		}
		names[s.Name] = struct{}{}
	}
	slices.SortFunc(out, func(a, b Sample) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), slices.CompareFunc(a.Labels, b.Labels, compareLabel))
	})
	for i, s := range out {
		if i == 0 || s.Name != out[i-1].Name {
			if s.Kind == HistogramKind {
				for _, suffix := range [...]string{"_bucket", "_sum", "_count"} {
					if _, ok := names[s.Name+suffix]; ok {
						return nil, fmt.Errorf("observe: histogram %q collides with metric %q", s.Name, s.Name+suffix)
					}
				}
			}
			continue
		}
		prev := out[i-1]
		if slices.Equal(prev.Labels, s.Labels) {
			return nil, fmt.Errorf("observe: duplicate series for %q", s.Name)
		}
		if !sameFamily(prev, s) {
			return nil, fmt.Errorf("observe: inconsistent family %q", s.Name)
		}
	}
	return out, nil
}

func compareLabel(a, b Label) int {
	return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Value, b.Value))
}

func validateSample(s Sample) error {
	switch s.Kind {
	case CounterKind, GaugeKind:
		if s.Histogram != nil || !finite(s.Value) || (s.Kind == CounterKind && s.Value < 0) {
			return errors.New("invalid scalar value")
		}
	case HistogramKind:
		h := s.Histogram
		if h == nil || s.Value != 0 || !finite(h.Sum) || (h.NonNegative && h.Sum < 0) || (h.Count == 0 && h.Sum != 0) {
			return errors.New("invalid histogram")
		}
		if len(h.Buckets) > MaxBuckets {
			return fmt.Errorf("histogram exceeds %d explicit buckets", MaxBuckets)
		}
		prevBound, prevCount := math.Inf(-1), uint64(0)
		for _, b := range h.Buckets {
			if !finite(b.UpperBound) || b.UpperBound <= prevBound ||
				(h.NonNegative && b.UpperBound < 0 && b.Count != 0) || b.Count < prevCount || b.Count > h.Count {
				return errors.New("invalid histogram bucket bounds or counts")
			}
			prevBound, prevCount = b.UpperBound, b.Count
		}
	default:
		return errors.New("unsupported metric kind")
	}
	return nil
}

func sameFamily(a, b Sample) bool {
	if a.Help != b.Help || a.Kind != b.Kind ||
		!slices.EqualFunc(a.Labels, b.Labels, func(x, y Label) bool { return x.Name == y.Name }) {
		return false
	}
	return a.Kind != HistogramKind || a.Histogram.NonNegative == b.Histogram.NonNegative && slices.EqualFunc(a.Histogram.Buckets, b.Histogram.Buckets,
		func(x, y Bucket) bool { return x.UpperBound == y.UpperBound })
}
