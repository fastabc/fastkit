package observe

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// ValidateLabels validates and returns a sorted clone of labels suitable for
// attaching as constant labels across metric families. It rejects invalid
// names, "__*" prefixes, the histogram reserved "le" label, invalid UTF-8
// values, duplicates, and any name listed in reserved.
func ValidateLabels(labels []Label, reserved ...string) ([]Label, error) {
	if len(labels) == 0 {
		return nil, nil
	}
	out := slices.Clone(labels)
	slices.SortFunc(out, func(a, b Label) int { return strings.Compare(a.Name, b.Name) })
	for i, l := range out {
		if !validIdentifier(l.Name, false) || strings.HasPrefix(l.Name, "__") || l.Name == "le" || !utf8.ValidString(l.Value) {
			return nil, fmt.Errorf("observe: invalid label %q", l.Name)
		}
		if i > 0 && out[i-1].Name == l.Name {
			return nil, fmt.Errorf("observe: duplicate label %q", l.Name)
		}
		if slices.Contains(reserved, l.Name) {
			return nil, fmt.Errorf("observe: label %q conflicts with reserved dimension", l.Name)
		}
	}
	return out, nil
}

type labeledSource struct {
	src    Source
	labels []Label
}

// WithLabels returns a Source that attaches fixed labels to every sample
// produced by src without mutating underlying sample slices. Collisions with
// existing sample labels are rejected during snapshot validation or exposition.
func WithLabels(src Source, labels ...Label) (Source, error) {
	if isNilValue(src) {
		return nil, errors.New("observe: nil metrics source")
	}
	base, err := ValidateLabels(labels)
	if err != nil {
		return nil, err
	}
	if len(base) == 0 {
		return src, nil
	}
	return &labeledSource{src: src, labels: base}, nil
}

func (s *labeledSource) Snapshot() []Sample {
	raw := s.src.Snapshot()
	if len(raw) == 0 {
		return nil
	}
	out := make([]Sample, len(raw))
	for i, sample := range raw {
		merged := make([]Label, 0, len(sample.Labels)+len(s.labels))
		merged = append(merged, sample.Labels...)
		merged = append(merged, s.labels...)
		sample.Labels = merged
		out[i] = sample
	}
	return out
}
