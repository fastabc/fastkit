package file_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/file"
)

func BenchmarkFilePutAtScale(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("objects=%d", n), func(b *testing.B) {
			s, err := file.Open(filepath.Join(b.TempDir(), "state"), file.Options{CompactOps: 10000})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = s.Close() })
			ctx := context.Background()
			// Seed in one atomic Apply to keep setup fast.
			changes := make([]objstore.Change, n)
			for i := range n {
				changes[i] = objstore.Change{Object: objstore.Object{
					Key:  objstore.Key{Scope: "default", Kind: "Route", Name: fmt.Sprintf("r-%04d", i)},
					Data: []byte(`{"host":"a.example","path":"/"}`),
				}}
			}
			if _, err := s.Apply(ctx, changes); err != nil {
				b.Fatal(err)
			}
			if err := s.Compact(); err != nil {
				b.Fatal(err)
			}
			hot := objstore.Object{
				Key:  objstore.Key{Scope: "default", Kind: "Route", Name: "hot"},
				Data: []byte(`{"host":"b.example","path":"/"}`),
			}
			b.ResetTimer()
			for b.Loop() {
				if _, err := s.Put(ctx, hot); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkFilePutParallel(b *testing.B) {
	s, err := file.Open(filepath.Join(b.TempDir(), "parallel"), file.Options{CompactOps: 100000})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	var seq atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		id := seq.Add(1)
		obj := objstore.Object{
			Key:  objstore.Key{Scope: "default", Kind: "Route", Name: fmt.Sprintf("worker-%04d", id)},
			Data: []byte(`{"host":"a.example","path":"/"}`),
		}
		for pb.Next() {
			if _, err := s.Put(ctx, obj); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
