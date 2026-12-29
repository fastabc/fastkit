package encrypted_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"testing"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/encrypted"
	"github.com/fastabc/fastkit/objstore/memory"
)

func BenchmarkEncryptedPutGetList(b *testing.B) {
	ctx := context.Background()
	var k1, k2 [32]byte
	_, _ = rand.Read(k1[:])
	_, _ = rand.Read(k2[:])
	ring, err := cryptox.NewStaticKeyRing("k1", map[string][32]byte{"k1": k1, "k2": k2})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = ring.Close() })

	open := func(b *testing.B) *encrypted.Store {
		b.Helper()
		mem := memory.New()
		b.Cleanup(func() { _ = mem.Close() })
		enc, err := encrypted.Wrap(mem, encrypted.Policy{Scope: "bench", ProtectAll: true, Keys: ring})
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = enc.Close() })
		return enc
	}
	payload := bytes.Repeat([]byte("s"), 512)
	b.Run("Put", func(b *testing.B) {
		enc := open(b)
		obj := objstore.Object{Key: objstore.Key{Scope: "default", Kind: "cfg", Name: "hot"}, Data: payload}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := enc.Put(ctx, obj); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Get", func(b *testing.B) {
		enc := open(b)
		k := objstore.Key{Scope: "default", Kind: "cfg", Name: "hot"}
		if _, err := enc.Create(ctx, objstore.Object{Key: k, Data: payload}); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := enc.Get(ctx, k); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("List100", func(b *testing.B) {
		enc := open(b)
		for i := range 100 {
			k := objstore.Key{Scope: "default", Kind: "cfg", Name: fmt.Sprintf("k-%03d", i)}
			if _, err := enc.Create(ctx, objstore.Object{Key: k, Data: payload}); err != nil {
				b.Fatal(err)
			}
		}
		r := objstore.Range{Scope: "default", Kind: "cfg"}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if items, err := enc.List(ctx, r); err != nil || len(items) != 100 {
				b.Fatalf("List = (%d, %v)", len(items), err)
			}
		}
	})
}
