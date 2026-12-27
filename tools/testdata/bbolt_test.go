package consumer

import (
	"crypto/rand"
	"path/filepath"
	"testing"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/bbolt"
	"github.com/fastabc/fastkit/objstore/encrypted"
)

func TestOptionalBboltSubmoduleConsumer(t *testing.T) {
	var (
		_ objstore.Store         = (*bbolt.Store)(nil)
		_ objstore.MetaLister    = (*bbolt.Store)(nil)
		_ objstore.LeaseStore    = (*bbolt.Store)(nil)
		_ objstore.ResumeWatcher = (*bbolt.Store)(nil)
	)
	if _, err := bbolt.Open("relative/path", bbolt.Options{}); err == nil {
		t.Fatal("expected error for relative directory")
	}
	st, err := bbolt.Open(filepath.Join(t.TempDir(), "state"), bbolt.Options{NoSync: true})
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	defer st.Close()

	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		t.Fatal(err)
	}
	ring, err := cryptox.NewStaticKeyRing("k1", map[string][32]byte{"k1": key})
	if err != nil {
		t.Fatal(err)
	}
	defer ring.Close()

	enc, err := encrypted.Wrap(st, encrypted.Policy{
		Scope:      "spiffe://consumer.local/bbolt:1",
		ProtectAll: true,
		Keys:       ring,
	})
	if err != nil {
		t.Fatalf("encrypted.Wrap(bbolt.Store): %v", err)
	}
	if ls, ok := objstore.LeaseStoreOf(enc); !ok || ls != st {
		t.Fatalf("LeaseStoreOf(enc) = (%v, %v), want st", ls, ok)
	}
	if !objstore.SupportsResumeWatch(st) || !objstore.SupportsResumeWatch(enc) {
		t.Fatal("SupportsResumeWatch(bbolt) returned false")
	}
}
