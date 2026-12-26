package consumer

import (
	"crypto/rand"
	"testing"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/encrypted"
	"github.com/fastabc/fastkit/objstore/etcd"
)

func TestOptionalEtcdSubmoduleConsumer(t *testing.T) {
	var (
		_ objstore.Store              = (*etcd.Store)(nil)
		_ objstore.MetaLister         = (*etcd.Store)(nil)
		_ objstore.LeaseStore         = (*etcd.Store)(nil)
		_ objstore.TransactionLimiter = (*etcd.Store)(nil)
		_ objstore.ResumeWatcher      = (*etcd.Store)(nil)
	)
	if _, err := etcd.Open(t.Context(), etcd.Config{}); err == nil {
		t.Fatal("expected error for missing endpoints")
	}
	if _, err := etcd.Open(t.Context(), etcd.Config{
		Endpoints: []string{"127.0.0.1:2379"},
		CertFile:  "client.pem",
	}); err == nil {
		t.Fatal("expected error for incomplete TLS config")
	}
	st := etcd.New(nil, "/consumer/prefix/")
	if st.Prefix() != "/consumer/prefix" {
		t.Fatalf("unexpected prefix: %q", st.Prefix())
	}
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
		Scope:      "spiffe://consumer.local/etcd:1",
		ProtectAll: true,
		Keys:       ring,
	})
	if err != nil {
		t.Fatalf("encrypted.Wrap(etcd.Store): %v", err)
	}
	if ls, ok := objstore.LeaseStoreOf(enc); !ok || ls != st {
		t.Fatalf("LeaseStoreOf(enc) = (%v, %v), want st", ls, ok)
	}
	if !objstore.SupportsResumeWatch(st) || !objstore.SupportsResumeWatch(enc) {
		t.Fatal("SupportsResumeWatch(etcd) returned false")
	}
}
