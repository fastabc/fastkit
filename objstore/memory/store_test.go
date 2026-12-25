package memory_test

import (
	"context"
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
