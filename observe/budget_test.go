package observe

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestMeasurementDomainAndBudget(t *testing.T) {
	r := NewRegistry()
	h, e := r.NonNegativeHistogram("latency", "", []float64{1})
	if e != nil {
		t.Fatal(e)
	}
	if e = h.Observe(2); e != nil {
		t.Fatal(e)
	}
	if h.Observe(-1) == nil {
		t.Fatal("negative observation admitted")
	}
	ss, e := Prepare(r.Snapshot())
	if e != nil || len(ss) != 1 || !ss[0].Histogram.NonNegative || ss[0].Histogram.Count != 1 || ss[0].Histogram.Sum != 2 {
		t.Fatal(ss, e)
	}
	if _, e = r.Histogram("latency", "", []float64{1}, Label{"x", "1"}); e == nil {
		t.Fatal("ambiguous domain")
	}
	c, e := Measure(ss[0])
	if e != nil || c.Series != 1 || c.Points != 4 || !c.Fits() {
		t.Fatal(c, e)
	}
	ss[0].Labels = []Label{{"x", strings.Repeat("x", MaxLabelBytes+1)}}
	if _, e = Prepare(ss); e == nil {
		t.Fatal("huge label accepted")
	}
	if _, e = r.Counter("x", "", ss[0].Labels...); e == nil {
		t.Fatal("huge label registered")
	}
}
func TestSnapshotBudgetsFailWithoutTruncating(t *testing.T) {
	h := &HistogramSnapshot{Buckets: make([]Bucket, MaxBuckets)}
	for i := range h.Buckets {
		h.Buckets[i].UpperBound = float64(i)
	}
	n := MaxExpandedPoints/(MaxBuckets+3) + 1
	s := make([]Sample, n)
	for i := range s {
		s[i] = Sample{Name: "h", Kind: HistogramKind, Histogram: h, Labels: []Label{{"i", strconv.Itoa(i)}}}
	}
	if _, e := Prepare(s); e != errBudget {
		t.Fatal(e)
	}
	src := MultiSource(SourceFunc(func() []Sample { return s[:n/2] }), SourceFunc(func() []Sample { return s[n/2:] }))
	if got := src.Snapshot(); len(got) != 1 || ValidateSnapshot(got) != errBudget {
		t.Fatal("over-budget source silently cropped")
	}
	// Byte charge is separate from expanded point count.
	s = s[:500]
	for i := range s {
		s[i].Labels = []Label{{"x", strings.Repeat("y", MaxLabelBytes)}}
	}
	if _, e := Prepare(s); e != errBudget {
		t.Fatal(e)
	}
}

type nilMapSource map[string]string

func (nilMapSource) Snapshot() []Sample { panic("nil source invoked") }

type nilChanSource chan int

func (nilChanSource) Snapshot() []Sample { panic("nil source invoked") }

type nilSliceSource []Sample

func (nilSliceSource) Snapshot() []Sample { panic("nil source invoked") }
func TestMissingSourcesAndIndependentPrepare(t *testing.T) {
	for _, s := range []Source{nilMapSource(nil), nilSliceSource(nil), nilChanSource(nil), SourceFunc(nil), (*Registry)(nil)} {
		if r := MultiSource(s); len(r.Snapshot()) != 0 {
			t.Fatal("not skipped")
		}
		if _, e := WithLabels(s); e == nil {
			t.Fatal("typed nil bound")
		}
	}
	r := NewRegistry()
	h, _ := r.Histogram("hist", "", []float64{1})
	_ = h.Observe(-2)
	s := r.Snapshot()
	p, e := Prepare(s)
	if e != nil {
		t.Fatal(e)
	}
	p[0].Histogram.Buckets[0].Count = 99
	if slices.Equal(s[0].Histogram.Buckets, p[0].Histogram.Buckets) {
		t.Fatal("caller-owned buckets overwritten")
	}
}
