package file

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
)

// Measure both the capture critical section and whole checkpoint under load.
func BenchmarkCheckpoint(b *testing.B) {
	for _, pct := range []int{1, 100} {
		for _, size := range []int{128, 1024} {
			b.Run(fmt.Sprintf("labels%d/bytes%d", pct, size), func(b *testing.B) {
				st, err := Open(filepath.Join(b.TempDir(), "db"), Options{CompactOps: 1000000, CompactBytes: 1 << 30})
				if err != nil {
					b.Fatal(err)
				}
				defer func() { _ = st.Close() }()
				changes := make([]objstore.Change, 3000)
				for i := range changes {
					o := objstore.Object{Key: objstore.Key{Kind: "bench", Name: fmt.Sprintf("%05d", i)}, Data: make([]byte, size)}
					if i%100 < pct {
						o.Labels = map[string]string{"a": "b"}
					}
					changes[i].Object = o
				}
				if _, err := st.Apply(b.Context(), changes); err != nil {
					b.Fatal(err)
				}
				b.Run("capture", func(b *testing.B) {
					for b.Loop() {
						st.Lock()
						snap := memengine.CaptureLocked(st.Engine)
						st.Unlock()
						if len(snap.Objects) != len(changes) {
							b.Fatal("short capture")
						}
					}
				})
				b.Run("compact", func(b *testing.B) {
					stop, done := make(chan struct{}), make(chan struct{})
					var reads, writes []int64
					var m runtime.MemStats
					runtime.GC()
					runtime.ReadMemStats(&m)
					startGC := m.NumGC
					peak := m.HeapAlloc
					go func() {
						defer close(done)
						for {
							select {
							case <-stop:
								return
							default:
							}
							start := time.Now()
							if _, err := st.Get(b.Context(), changes[0].Object.Key); err != nil {
								b.Error(err)
								return
							}
							reads = append(reads, time.Since(start).Nanoseconds())
							start = time.Now()
							if _, err := st.Put(b.Context(), changes[0].Object); err != nil {
								b.Error(err)
								return
							}
							writes = append(writes, time.Since(start).Nanoseconds())
						}
					}()
					for b.Loop() {
						if err := st.Compact(); err != nil {
							b.Error(err)
							break
						}
						runtime.ReadMemStats(&m)
						peak = max(peak, m.HeapAlloc)
					}
					close(stop)
					<-done
					for name, times := range map[string][]int64{"read": reads, "write": writes} {
						slices.Sort(times)
						if len(times) == 0 {
							b.Fatal("no concurrent samples")
						}
						for _, p := range []int{95, 99} {
							b.ReportMetric(float64(times[(len(times)-1)*p/100]), fmt.Sprintf("%s-p%d-ns", name, p))
						}
					}
					b.ReportMetric(float64(peak), "sampled-heap-B")
					b.ReportMetric(float64(m.NumGC-startGC)/float64(b.N), "gc/op")
				})
			})
		}
	}
}
