package bbolt

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

func BenchmarkLiveLeases(b *testing.B) {
	for _, n := range []int{0, 100, 1000, 10000} {
		for _, noSync := range []bool{true, false} {
			b.Run(fmt.Sprintf("leases%d/noSync%t", n, noSync), func(b *testing.B) {
				dir := filepath.Join(b.TempDir(), "db")
				opts := Options{NoSync: true, WatchHistory: 16, LeaseSweepInterval: time.Hour}
				seed, err := Open(dir, opts)
				if err != nil {
					b.Fatal(err)
				}
				defer func() { _ = seed.Close() }()
				for range n {
					if _, err := seed.GrantLease(b.Context(), time.Hour); err != nil {
						b.Fatal(err)
					}
				}
				if err := seed.Close(); err != nil {
					b.Fatal(err)
				}
				opts.NoSync = noSync
				st, err := Open(dir, opts)
				if err != nil {
					b.Fatal(err)
				}
				defer func() { _ = st.Close() }()
				obj := objstore.Object{Key: objstore.Key{Kind: "bench", Name: "one"}, Data: make([]byte, 128)}
				for range 32 {
					if _, err := st.Put(b.Context(), obj); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := st.Put(b.Context(), obj); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkConcurrentPut(b *testing.B) {
	st, err := Open(filepath.Join(b.TempDir(), "db"), Options{NoSync: true, WatchHistory: 16, LeaseSweepInterval: time.Hour})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	obj := objstore.Object{Key: objstore.Key{Kind: "bench", Name: "one"}, Data: make([]byte, 128)}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := st.Put(b.Context(), obj); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkWatchHub(b *testing.B) {
	for _, size := range []int{1024, 65536} {
		for _, subscribers := range []int{0, 1, 32} {
			for _, mode := range []string{"match", "miss", "overflow"} {
				if subscribers != 0 && mode == "overflow" || subscribers == 0 && mode != "overflow" {
					continue
				}
				b.Run(fmt.Sprintf("%d/%d/%s", size, subscribers, mode), func(b *testing.B) {
					h := newWatchHub(0, 32, 1)
					defer h.close()
					r := objstore.Range{Kind: "item"}
					if mode == "miss" {
						r.Kind = "different"
					}
					var channels []<-chan objstore.RevisionBatch
					for range subscribers {
						c, err := h.watch(b.Context(), []objstore.Range{r})
						if err != nil {
							b.Fatal(err)
						}
						channels = append(channels, c)
					}
					obj := objstore.Object{Key: objstore.Key{Kind: "item", Name: "one"}, Data: make([]byte, size)}
					batch := objstore.RevisionBatch{Events: []objstore.Event{{Type: objstore.EventPut, Object: obj}}}
					for range 64 {
						batch.Revision++
						h.publish(batch, nil)
						if mode == "match" {
							for _, ch := range channels {
								<-ch
							}
						}
					}
					b.ReportAllocs()
					for b.Loop() {
						if mode == "overflow" {
							ch, err := h.watchFrom(b.Context(), batch.Revision-32, nil)
							if err != nil {
								b.Fatal(err)
							}
							if _, ok := <-ch; ok {
								b.Fatal("partial replay")
							}
						} else {
							batch.Revision++
							h.publish(batch, nil)
							if mode == "match" {
								for _, ch := range channels {
									if v := <-ch; v.Revision != batch.Revision {
										b.Fatal("missing batch")
									}
								}
							}
						}
					}
					runtime.GC()
					var m runtime.MemStats
					runtime.ReadMemStats(&m)
					b.ReportMetric(float64(m.HeapAlloc), "live-B")
					runtime.KeepAlive(h)
				})
			}
		}
	}
}
