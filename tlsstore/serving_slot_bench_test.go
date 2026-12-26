package tlsstore_test

import (
	"crypto/tls"
	"testing"

	"github.com/fastabc/fastkit/tlsstore"
)

// BenchmarkStrictServingSlot measures strict serving slots where rotations
// verify new material and install a fresh generation into the existing slot.
// All PEM setup is outside timing.
func BenchmarkStrictServingSlot(b *testing.B) {
	const host = "serving.example.test"
	var pairs [2]*tls.Certificate
	for i := range pairs {
		pair := makeCert(b, []string{host}, 30)
		pairs[i] = &pair
	}
	newSlot := func(b *testing.B) (*tlsstore.Slot, *tlsstore.Store) {
		b.Helper()
		slot, err := tlsstore.NewSlot(pairs[0], tlsstore.SlotOptions{StrictVerify: true})
		if err != nil {
			b.Fatal(err)
		}
		store := tlsstore.NewStore()
		store.Replace([]tlsstore.Entry{{DNSNames: []string{host}, Slot: slot}}, nil)
		return slot, store
	}
	b.Run("Exact", func(b *testing.B) {
		_, store := newSlot(b)
		hello := &tls.ClientHelloInfo{ServerName: host}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if cert, err := store.GetCertificate(hello); cert == nil || err != nil {
				b.Fatalf("strict serving lookup failed: %v", err)
			}
		}
	})
	b.Run("VerifiedSwap", func(b *testing.B) {
		slot, _ := newSlot(b)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := slot.SwapVerified(pairs[(i+1)%2]); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ParallelLookupWithSwap1In128", func(b *testing.B) {
		slot, store := newSlot(b)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			hello := &tls.ClientHelloInfo{ServerName: host}
			for n := uint64(0); pb.Next(); n++ {
				if n%128 == 127 {
					if _, err := slot.SwapVerified(pairs[(1+n/128)%2]); err != nil {
						b.Error(err)
						return
					}
				} else if cert, err := store.GetCertificate(hello); cert == nil || err != nil {
					b.Errorf("strict serving lookup failed: %v", err)
					return
				}
			}
		})
	})
}
