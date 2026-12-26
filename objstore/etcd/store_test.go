package etcd_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/fastabc/fastkit/cryptox"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/conformance"
	"github.com/fastabc/fastkit/objstore/encrypted"
	"github.com/fastabc/fastkit/objstore/etcd"
	"github.com/fastabc/fastkit/objstore/etcd/etcdtest"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func TestOpenValidation(t *testing.T) {
	ctx := t.Context()
	if _, err := etcd.Open(ctx, etcd.Config{}); err == nil {
		t.Fatal("expected error for missing endpoints")
	}
	if _, err := etcd.Open(ctx, etcd.Config{Endpoints: []string{"127.0.0.1:2379"}, CertFile: "cert.pem"}); err == nil {
		t.Fatal("expected error for missing CAFile/KeyFile")
	}
}

type encryptedEtcdBackend struct {
	*encrypted.Store
	objstore.LeaseStore
}

func TestEtcdConformanceAndEncryptedStack(t *testing.T) {
	endpoints := etcdtest.Endpoints(t)

	t.Run("Conformance", func(t *testing.T) {
		conformance.RunBackend(t, func(t *testing.T) conformance.Backend {
			st, _, _ := etcdtest.OpenIsolatedStore(t, endpoints, "/fastkit-conformance")
			return st
		}, conformance.Options{
			ServerSideLeaseExpiry: true,
			ObjectLeaseTTL:        time.Second,
		})
	})

	t.Run("EncryptedConformanceAndZeroPlaintext", func(t *testing.T) {
		var k1 [32]byte
		if _, err := rand.Read(k1[:]); err != nil {
			t.Fatal(err)
		}
		ring, err := cryptox.NewStaticKeyRing("k1", map[string][32]byte{"k1": k1})
		if err != nil {
			t.Fatal(err)
		}
		defer ring.Close()

		conformance.RunBackend(t, func(t *testing.T) conformance.Backend {
			raw, _, _ := etcdtest.OpenIsolatedStore(t, endpoints, "/fastkit-enc-conformance")
			enc, err := encrypted.Wrap(raw, encrypted.Policy{
				Scope: "etcd-test",
				Kinds: map[string]bool{"cfg": true, "bundle": true, "ep": true},
				Keys:  ring,
			})
			if err != nil {
				t.Fatal(err)
			}
			return encryptedEtcdBackend{Store: enc, LeaseStore: raw}
		}, conformance.Options{
			ServerSideLeaseExpiry: true,
			ObjectLeaseTTL:        time.Second,
		})

		// Verify raw etcd contains only ciphertext for protected keys.
		raw, _, _ := etcdtest.OpenIsolatedStore(t, endpoints, "/fastkit-enc-rawcheck")
		enc, err := encrypted.Wrap(raw, encrypted.Policy{
			Scope:      "spiffe://etcd.local/cluster:1",
			ProtectAll: true,
			Keys:       ring,
		})
		if err != nil {
			t.Fatal(err)
		}
		if ls, ok := objstore.LeaseStoreOf(enc); !ok || ls != raw {
			t.Fatalf("LeaseStoreOf(enc) = (%v, %v), want raw", ls, ok)
		}
		key := objstore.Key{Scope: "acme", Kind: "secret.bundle", Name: "tls"}
		if _, err := enc.Create(t.Context(), objstore.Object{Key: key, Data: []byte("-----BEGIN PRIVATE KEY-----")}); err != nil {
			t.Fatal(err)
		}
		rawObj, err := raw.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(rawObj.Data, []byte("PRIVATE KEY")) {
			t.Fatal("plaintext leaked into etcd")
		}

		// Compact past rawObj.Revision and confirm WatchFrom closes cleanly on ErrCompacted.
		k2 := objstore.Key{Scope: "acme", Kind: "secret.bundle", Name: "tls-2"}
		o2, err := enc.Create(t.Context(), objstore.Object{Key: k2, Data: []byte("second")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Client().Compact(t.Context(), o2.Revision); err != nil {
			t.Fatalf("etcd Compact: %v", err)
		}
		compCh, err := enc.WatchFrom(t.Context(), rawObj.Revision-1, objstore.Range{Scope: "acme", Kind: "secret.bundle"})
		if err != nil {
			t.Fatalf("WatchFrom compacted: %v", err)
		}
		select {
		case _, ok := <-compCh:
			if ok {
				t.Fatal("expected closed channel after etcd compaction")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for compacted WatchFrom channel close")
		}
	})

	t.Run("TransactionLimitDeleteBatchChunkingAndServerLeaseExpiry", func(t *testing.T) {
		ctx := t.Context()
		st, err := etcd.Open(ctx, etcd.Config{
			Endpoints:   endpoints,
			Prefix:      "/fastkit-limits/" + etcdtest.RandomHexToken(t, 6),
			DialTimeout: 5 * time.Second,
			MaxTxnOps:   4,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, _ = st.Client().Delete(cleanCtx, st.Prefix(), clientv3.WithPrefix())
			_ = st.Close()
		})
		if got := objstore.MaxTransactionChanges(st); got != 3 {
			t.Fatalf("MaxTransactionChanges = %d, want 3", got)
		}
		tooMany := make([]objstore.Change, 4)
		for i := range tooMany {
			tooMany[i] = objstore.Change{Object: objstore.Object{
				Key:  objstore.Key{Scope: "s", Kind: "k", Name: fmt.Sprintf("n-%d", i)},
				Data: []byte("x"),
			}}
		}
		if _, err := st.Apply(ctx, tooMany); !errors.Is(err, objstore.ErrTransactionTooLarge) {
			t.Fatalf("oversized Apply = %v, want ErrTransactionTooLarge", err)
		}

		// DeleteBatch chunks safely across MaxTxnOps boundary.
		var keys []objstore.Key
		for i := range 9 {
			k := objstore.Key{Scope: "s", Kind: "batch", Name: fmt.Sprintf("item-%02d", i)}
			if _, err := st.Create(ctx, objstore.Object{Key: k, Data: []byte("v")}); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, k)
		}
		removed, err := st.DeleteBatch(ctx, keys)
		if err != nil || removed != 9 {
			t.Fatalf("DeleteBatch = (%d, %v), want 9", removed, err)
		}

		// CrashableStore forces real etcd server-side lease expiry before takeover.
		crash := etcdtest.NewCrashableStore(st)
		l1, ok, err := crash.AcquireLease(ctx, objstore.LeaseRequest{
			Name: "ctrl", Holder: "rep-a", Metadata: `{"id":"rep-a"}`, TTL: time.Second,
		})
		if err != nil || !ok {
			t.Fatalf("AcquireLease rep-a = (%+v, %v, %v)", l1, ok, err)
		}
		crash.Crash()
		deadline := time.Now().Add(8 * time.Second)
		for {
			l2, ok, err := st.AcquireLease(ctx, objstore.LeaseRequest{
				Name: "ctrl", Holder: "rep-b", Metadata: `{"id":"rep-b"}`, TTL: 5 * time.Second,
			})
			if err == nil && ok && l2.Holder == "rep-b" && l2.Token != l1.Token {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("rep-b failed to acquire expired lease: l2=%+v ok=%v err=%v", l2, ok, err)
			}
			time.Sleep(150 * time.Millisecond)
		}
	})
}
