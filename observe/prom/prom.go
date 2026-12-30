// Package prom exposes explicitly mounted Prometheus text metrics.
package prom

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/fastabc/fastkit/observe"
	"github.com/fastabc/fastkit/observe/internal/nilcheck"
)

const promContentType = "text/plain; version=0.0.4; charset=utf-8"

// Write writes the Prometheus text exposition format, version 0.0.4.
// Custom snapshots use the same MaxSeries and MaxBuckets limits as Registry.
// Families and label sets are sorted without modifying samples. Invalid snapshots
// return an error before any bytes are written. Output errors may leave partial data.
func Write(w io.Writer, samples []observe.Sample) error {
	if nilcheck.Missing(w) {
		return errors.New("observe: nil Prometheus writer")
	}
	series, err := promPrepare(samples)
	if err != nil {
		return err
	}
	return promWrite(w, series)
}

// Handler serves an explicitly supplied source for GET and HEAD. It
// registers no routes and starts no listener; mount it on the desired mux. Invalid
// snapshots return HTTP 500 rather than a partial, apparently successful scrape.
func Handler(src observe.Source) http.Handler {
	slots := make(chan struct{}, 4) // per mounted endpoint, no process-global limit
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				http.Error(w, "scrape concurrency exceeded", http.StatusServiceUnavailable)
			}
			return
		}
		var series []promSeries
		var err error
		if !nilcheck.Missing(src) {
			series, err = promPrepare(src.Snapshot())
		} else {
			err = errors.New("nil metrics source")
		}
		if err != nil {
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(http.StatusInternalServerError)
			} else {
				http.Error(w, "invalid metrics snapshot", http.StatusInternalServerError)
			}
			return
		}
		w.Header().Set("Content-Type", promContentType)
		if r.Method == http.MethodGet {
			// A disconnected scraper cannot receive a second response or status.
			_ = promWrite(w, series)
		}
	})
}

type promSeries struct {
	sample observe.Sample
	labels string // escaped label pairs, without braces; also a unique sorting key
}

var (
	promHelpEscaper  = strings.NewReplacer("\\", "\\\\", "\n", "\\n")
	promLabelEscaper = strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\"", "\\\"")
)

func promPrepare(samples []observe.Sample) ([]promSeries, error) {
	normalized, err := observe.Prepare(samples)
	if err != nil {
		return nil, err
	}
	series := make([]promSeries, 0, len(normalized))
	for _, s := range normalized {
		var labels strings.Builder
		for i, l := range s.Labels {
			if i > 0 {
				labels.WriteByte(',')
			}
			labels.WriteString(l.Name)
			labels.WriteString("=\"")
			labels.WriteString(promLabelEscaper.Replace(l.Value))
			labels.WriteByte('"')
		}
		series = append(series, promSeries{sample: s, labels: labels.String()})
	}
	slices.SortFunc(series, func(a, b promSeries) int {
		return cmp.Or(cmp.Compare(a.sample.Name, b.sample.Name), cmp.Compare(a.labels, b.labels))
	})
	return series, nil
}

// Detect short writes even for oversized lines that bufio otherwise writes directly.
type promCheckedWriter struct{ dst io.Writer }

func (w promCheckedWriter) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	if n < 0 || n > len(p) {
		return 0, io.ErrShortWrite
	}
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	return n, err
}

func promWrite(w io.Writer, series []promSeries) error {
	bw := bufio.NewWriter(promCheckedWriter{w})
	var line bytes.Buffer
	emit := func(name, labels, bound, value string) error {
		line.Reset()
		line.WriteString(name)
		if labels != "" || bound != "" {
			line.WriteByte('{')
			line.WriteString(labels)
			if bound != "" {
				if labels != "" {
					line.WriteByte(',')
				}
				line.WriteString("le=\"")
				line.WriteString(bound)
				line.WriteByte('"')
			}
			line.WriteByte('}')
		}
		line.WriteByte(' ')
		line.WriteString(value)
		line.WriteByte('\n')
		_, err := bw.Write(line.Bytes())
		return err
	}
	last := ""
	for _, p := range series {
		s := p.sample
		if s.Name != last {
			last = s.Name
			if s.Help != "" {
				if _, err := fmt.Fprintf(bw, "# HELP %s %s\n", s.Name, promHelpEscaper.Replace(s.Help)); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintf(bw, "# TYPE %s %s\n", s.Name, s.Kind); err != nil {
				return err
			}
		}
		if s.Kind != observe.HistogramKind {
			if err := emit(s.Name, p.labels, "", promFloat(s.Value)); err != nil {
				return err
			}
			continue
		}
		h := s.Histogram
		for _, b := range h.Buckets {
			if err := emit(s.Name+"_bucket", p.labels, promBound(b.UpperBound), strconv.FormatUint(b.Count, 10)); err != nil {
				return err
			}
		}
		count := strconv.FormatUint(h.Count, 10)
		if err := emit(s.Name+"_bucket", p.labels, "+Inf", count); err != nil {
			return err
		}
		if err := emit(s.Name+"_sum", p.labels, "", promFloat(h.Sum)); err != nil {
			return err
		}
		if err := emit(s.Name+"_count", p.labels, "", count); err != nil {
			return err
		}
	}
	return bw.Flush()
}

func promFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

// Signed zeros compare equal as bucket bounds and must also share a wire label.
func promBound(v float64) string {
	if v == 0 {
		return "0"
	}
	return promFloat(v)
}
