package memory_test

import (
	"context"
	"fmt"
	"testing"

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
	defer s.Close()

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

func BenchmarkMemoryPut(b *testing.B) {
	s := memory.New()
	b.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	obj := objstore.Object{
		Key:  objstore.Key{Scope: "default", Kind: "cfg", Name: "hot"},
		Data: []byte(`{"host":"a.example"}`),
	}
	b.ResetTimer()
	for b.Loop() {
		if _, err := s.Put(ctx, obj); err != nil {
			b.Fatal(err)
		}
	}
}
