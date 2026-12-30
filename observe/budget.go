package observe

import "errors"

const (
	// MaxExpandedPoints limits scalar lines after classic histogram expansion.
	MaxExpandedPoints = 1 << 20
	// MaxSnapshotBytes bounds conservative expanded text cost, not process RSS.
	MaxSnapshotBytes = 256 << 20
	// MaxLabels caps dimensions per series.
	MaxLabels = 64
	// MaxLabelBytes limits each metadata string (metric name, help, label name or value).
	MaxLabelBytes = 4096
)

var errBudget = errors.New("observe: expanded metric snapshot budget exceeded")

// Cost is the size charged to the snapshot budget. Hosts may reserve capacity
// for known producers before registering additional dynamic series.
type Cost struct{ Series, Points, Bytes int }

// Fits reports whether all three non-negative dimensions fit the default limits.
// Use bounded arithmetic when adding costs supplied by untrusted producers.
func (v Cost) Fits() bool {
	return v.Series >= 0 && v.Series <= MaxSeries && v.Points >= 0 && v.Points <= MaxExpandedPoints && v.Bytes >= 0 && v.Bytes <= MaxSnapshotBytes
}

// Measure computes the resource charge of a series shape without recording it.
// It checks dimension/string limits, not data validity or family conflicts.
func Measure(sample Sample) (Cost, error) {
	n := 0
	if sample.Histogram != nil {
		n = len(sample.Histogram.Buckets)
	}
	c, e := seriesCost(sample.Name, sample.Help, sample.Labels, n, sample.Kind == HistogramKind)
	if e != nil {
		return Cost{}, e
	}
	return Cost{Series: 1, Points: int(c.points), Bytes: int(c.bytes)}, nil
}

type cost struct{ points, bytes int64 }

func (c *cost) add(other cost) bool {
	if other.points > MaxExpandedPoints-c.points || other.bytes > MaxSnapshotBytes-c.bytes {
		return false
	}
	c.points += other.points
	c.bytes += other.bytes
	return true
}

func seriesCost(name, help string, labels []Label, bounds int, hist bool) (cost, error) {
	if len(name) > MaxLabelBytes || len(help) > MaxLabelBytes || len(labels) > MaxLabels {
		return cost{}, errBudget
	}
	if bounds > MaxBuckets {
		return cost{}, errors.New("observe: histogram exceeds maximum explicit buckets")
	}
	points := 1
	if hist {
		points = bounds + 3
	}
	// Reserve escaped worst-case labels plus syntax, numeric formatting and
	// help/type headers. This is a resource budget, not the exact wire length.
	width := 96 + len(name)
	for _, l := range labels {
		if len(l.Name) > MaxLabelBytes || len(l.Value) > MaxLabelBytes {
			return cost{}, errBudget
		}
		width += len(l.Name) + 2*len(l.Value) + 5
	}
	return cost{int64(points), int64(points)*int64(width) + int64(2*len(help)+2*len(name)+32)}, nil
}

// The Source contract has no error result. Built-in composing adapters emit a
// single invalid sample instead of silently truncating a failed aggregation.
// Prepare translates it to the same budget error before either exporter writes.
const rejectedKind Kind = "_observe_budget_exceeded"

func rejectedSnapshot() []Sample { return []Sample{{Kind: rejectedKind}} }
