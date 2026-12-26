package memory_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/conformance"
	"github.com/fastabc/fastkit/objstore/memory"
)

func TestMemoryConformance(t *testing.T) {
	conformance.RunBackend(t, func(t *testing.T) conformance.Backend {
		s := memory.New()
		t.Cleanup(func() { _ = s.Close() })
		return s
	}, conformance.Options{})
}

func TestMemoryWatchFromEvictionClosesChannel(t *testing.T) {
	ctx := t.Context()
	s := memory.New()
	defer func() { _ = s.Close() }()

	first, err := s.Create(ctx, objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "k0"}, Data: []byte("0")})
	if err != nil {
		t.Fatal(err)
	}
	// Exceed the 1024-entry default history ring so first.Revision is evicted.
	for i := 1; i <= 1100; i++ {
		if _, err := s.Put(ctx, objstore.Object{
			Key:  objstore.Key{Kind: "cfg", Name: fmt.Sprintf("k%d", i%16)},
			Data: []byte("v"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	ch, err := s.WatchFrom(ctx, first.Revision, objstore.Range{Kind: "cfg"})
	if err != nil {
		t.Fatalf("WatchFrom evicted: %v", err)
	}
	if _, ok := <-ch; ok {
		t.Fatal("expected closed channel when afterRevision was evicted from history")
	}
}

func TestMemoryNewWithOptions(t *testing.T) {
	ctx := t.Context()
	s := memory.NewWithOptions(memory.Options{WatchBuffer: 16, WatchHistory: 4})
	defer func() { _ = s.Close() }()

	first, err := s.Create(ctx, objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "k0"}, Data: []byte("0")})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		if _, err := s.Put(ctx, objstore.Object{Key: objstore.Key{Kind: "cfg", Name: "k0"}, Data: []byte("v")}); err != nil {
			t.Fatal(err)
		}
	}
	ch, err := s.WatchFrom(ctx, first.Revision, objstore.Range{Kind: "cfg"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := <-ch; ok {
		t.Fatal("expected closed channel after exceeding WatchHistory=4")
	}
}

func BenchmarkMemoryPut(b *testing.B) {
	s := memory.New()
	b.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	obj := objstore.Object{
		Key:  objstore.Key{Scope: "default", Kind: "cfg", Name: "hot"},
		Data: []byte(`{"host":"a.example"}`),
	}
	// Pre-fill history ring so steady-state ring wrap is measured.
	for range 1024 {
		if _, err := s.Put(ctx, obj); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := s.Put(ctx, obj); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMemoryListNamePrefix10k(b *testing.B) {
	s := memory.New()
	b.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	for i := range 10_000 {
		prefix := "other"
		if i < 20 {
			prefix = "target"
		}
		k := objstore.Key{Scope: "default", Kind: "route", Name: fmt.Sprintf("%s/%05d", prefix, i)}
		if _, err := s.Create(ctx, objstore.Object{Key: k, Data: []byte("x")}); err != nil {
			b.Fatal(err)
		}
	}
	r := objstore.Range{Scope: "default", Kind: "route", NamePrefix: "target/"}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		items, err := s.List(ctx, r)
		if err != nil || len(items) != 20 {
			b.Fatalf("List = (%d, %v)", len(items), err)
		}
	}
}

func BenchmarkMemoryLeaseKeepAlive1k(b *testing.B) {
	s := memory.New()
	b.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	ids := make([]objstore.LeaseID, 1000)
	for i := range ids {
		id, err := s.GrantLease(ctx, time.Hour)
		if err != nil {
			b.Fatal(err)
		}
		ids[i] = id
	}
	b.ReportAllocs()
	b.ResetTimer()
	i := 0
	for b.Loop() {
		if err := s.KeepAlive(ctx, ids[i%len(ids)]); err != nil {
			b.Fatal(err)
		}
		i++
	}
}

// BenchmarkMemoryRangeProjection compares the same ordered 1K records with
// full values, bounded full values and a key-only bounded projection.
func BenchmarkMemoryRangeProjection(b *testing.B) {
	s := memory.New()
	b.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	payload := make([]byte, 4096)
	for i := range 1000 {
		key := objstore.Key{Scope: "bench", Kind: "projection", Name: fmt.Sprintf("item/%04d", i)}
		if _, err := s.Create(ctx, objstore.Object{Key: key, Data: payload, Labels: map[string]string{"scope": "bench"}}); err != nil {
			b.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		limit int
		keys  bool
		want  int
	}{
		{"Full", 0, false, 1000}, {"Limit10", 10, false, 10}, {"KeysOnly1000", 0, true, 1000}, {"KeysOnlyLimit10", 10, true, 10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			r := objstore.Range{Scope: "bench", Kind: "projection", Limit: tc.limit, KeysOnly: tc.keys}
			b.ReportAllocs()
			for b.Loop() {
				got, err := s.List(ctx, r)
				if err != nil || len(got) != tc.want {
					b.Fatalf("List = %d, %v", len(got), err)
				}
			}
		})
	}
}
