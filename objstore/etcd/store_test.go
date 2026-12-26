package etcd_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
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

func TestOpenValidationAndConfiguredEndpointsFrom(t *testing.T) {
	ctx := t.Context()
	if _, err := etcd.Open(ctx, etcd.Config{}); err == nil {
		t.Fatal("expected error for missing endpoints")
	}
	if _, err := etcd.Open(ctx, etcd.Config{Endpoints: []string{"127.0.0.1:2379"}, CertFile: "cert.pem"}); err == nil {
		t.Fatal("expected error for missing CAFile/KeyFile")
	}
	// Supplying both TLSConfig and PEM files is rejected fail-closed.
	if _, err := etcd.Open(ctx, etcd.Config{
		Endpoints: []string{"127.0.0.1:2379"},
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13},
		CAFile:    "ca.pem",
	}); err == nil {
		t.Fatal("expected error when both TLSConfig and PEM files are set")
	}
	t.Setenv("CUSTOM_ETCD_ADDRS", " 127.0.0.1:2379 , 127.0.0.1:2380 ")
	if got := etcdtest.ConfiguredEndpointsFrom("CUSTOM_ETCD_ADDRS"); len(got) != 2 || got[0] != "127.0.0.1:2379" || got[1] != "127.0.0.1:2380" {
		t.Fatalf("ConfiguredEndpointsFrom = %v", got)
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
		defer func() { _ = ring.Close() }()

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

	t.Run("FKO1BinaryFrameFailClosedAndCanceledContext", func(t *testing.T) {
		ctx := t.Context()
		st, _, prefix := etcdtest.OpenIsolatedStore(t, endpoints, "/fastkit-fko1")

		// Writing via etcd.Store stores FKO1 binary frame in raw etcd.
		kBin := objstore.Key{Scope: "acme", Kind: "cfg", Name: "modern"}
		if _, err := st.Create(ctx, objstore.Object{
			Key:    kBin,
			Labels: map[string]string{"env": "prod"},
			Data:   []byte("raw-binary-\x00-\xff-payload"),
		}); err != nil {
			t.Fatal(err)
		}
		rawKey := prefix + "/objects/cfg/acme/modern"
		resp, err := st.Client().Get(ctx, rawKey)
		if err != nil || len(resp.Kvs) != 1 || !bytes.HasPrefix(resp.Kvs[0].Value, []byte("FKO1")) {
			t.Fatalf("raw etcd value prefix mismatch: err=%v kvs=%d", err, len(resp.Kvs))
		}
		gotBin, err := st.Get(ctx, kBin)
		if err != nil || !bytes.Equal(gotBin.Data, []byte("raw-binary-\x00-\xff-payload")) || gotBin.Labels["env"] != "prod" {
			t.Fatalf("FKO1 Get = (%+v, %v)", gotBin, err)
		}

		// Non-FKO1 raw values in etcd must fail closed on both Get and ListMeta.
		corruptRawKey := prefix + "/objects/cfg/acme/non-fko1"
		corruptJSON := `{"data":"bGVnYWN5LXYx","labels":{"tier":"old"},"updatedAt":"2026-01-01T00:00:00Z"}`
		if _, err := st.Client().Put(ctx, corruptRawKey, corruptJSON); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Get(ctx, objstore.Key{Scope: "acme", Kind: "cfg", Name: "non-fko1"}); err == nil {
			t.Fatal("non-FKO1 Get succeeded, want fail-closed error")
		}
		if _, err := st.ListMeta(ctx, objstore.Range{Scope: "acme", Kind: "cfg"}); err == nil {
			t.Fatal("non-FKO1 ListMeta succeeded, want fail-closed error")
		}
		if _, err := st.Client().Delete(ctx, corruptRawKey); err != nil {
			t.Fatal(err)
		}

		// Canceled context must preserve context.Canceled rather than misclassifying as ErrConflict.
		canceled, stop := context.WithCancel(ctx)
		stop()
		if _, err := st.Create(canceled, objstore.Object{Key: kBin, Data: []byte("dup")}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Create = %v, want context.Canceled", err)
		}
	})
}

func TestNamedLeaseTermsAcrossMembers(t *testing.T) {
	ctx := t.Context()
	endpoints := etcdtest.StartCluster(t, 3).Endpoints()
	req := objstore.LeaseRequest{Name: "maintenance", Holder: "worker", TTL: 10 * time.Second}
	var previous int64
	for _, i := range []int{0, 1, 2, 0} {
		s, err := etcd.Open(ctx, etcd.Config{Endpoints: endpoints[i : i+1], Prefix: "/multi-member-terms", DialTimeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		lease, ok, err := s.AcquireLease(ctx, req)
		if err != nil || !ok || lease.Token <= previous {
			t.Fatalf("member %d: acquire = (%+v, %v, %v), previous term %d", i, lease, ok, err, previous)
		}
		if previous != 0 {
			stale := req
			stale.Token = previous
			if err := s.ReleaseLease(ctx, stale); !errors.Is(err, objstore.ErrConflict) {
				t.Fatalf("stale ReleaseLease = %v, want ErrConflict", err)
			}
		}
		req.Token, previous = lease.Token, lease.Token
		renewed, ok, err := s.RenewLease(ctx, req)
		if err != nil || !ok || renewed.Token != lease.Token {
			t.Fatalf("renew = (%+v, %v, %v), want unchanged term", renewed, ok, err)
		}
		if err := s.ReleaseLease(ctx, req); err != nil {
			t.Fatal(err)
		}
		keys, err := s.Client().Get(ctx, s.Prefix()+"/", clientv3.WithPrefix(), clientv3.WithCountOnly())
		if err != nil || keys.Count != 0 {
			t.Fatalf("released namespace = %+v, %v; want no keys", keys, err)
		}
	}
}

// A standby must keep observing a healthy leader after its original persisted
// expiry, without either renewal or observation generating an MVCC write.
func TestContendedNamedLeaseObservesNativeRenewal(t *testing.T) {
	ctx := t.Context()
	cluster := etcdtest.StartCluster(t, 1)
	leader, _, prefix := etcdtest.OpenIsolatedStore(t, cluster.Endpoints(), "/named-lease-observation")
	standby, err := etcd.Open(ctx, etcd.Config{Endpoints: cluster.Endpoints(), Prefix: prefix, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = standby.Close() })
	req := objstore.LeaseRequest{Name: "coordinator", Holder: "leader", Metadata: "active-endpoint", TTL: 5 * time.Second}
	first, acquired, err := leader.AcquireLease(ctx, req)
	if err != nil || !acquired {
		t.Fatalf("acquire leader: %t, %v", acquired, err)
	}
	req.Token = first.Token
	revision := func() (int64, int64) {
		t.Helper()
		res, err := leader.Client().Get(ctx, prefix+"/leases/coordinator")
		if err != nil || len(res.Kvs) != 1 {
			t.Fatalf("read lease revision: %v", err)
		}
		return res.Header.Revision, res.Kvs[0].ModRevision
	}
	clusterRev, keyRev := revision()
	renew := func() {
		t.Helper()
		got, ok, err := leader.RenewLease(ctx, req)
		if err != nil || !ok || got.Token != first.Token {
			t.Fatalf("renew leader: %+v, %t, %v", got, ok, err)
		}
	}
	// Remain the same live leader through the original persisted deadline.
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for time.Now().Before(first.ExpiresAt) {
		select {
		case <-ticker.C:
			renew()
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	renew()
	checkObserved := func(got objstore.Lease, ok bool, err error) {
		t.Helper()
		if err != nil || ok {
			t.Fatalf("standby unexpectedly acquired term: %t, %v", ok, err)
		}
		if got.Holder != first.Holder || got.Token != first.Token || got.Metadata != first.Metadata || !got.ExpiresAt.After(time.Now()) || !got.ExpiresAt.After(first.ExpiresAt) {
			t.Fatalf("standby did not observe still-current renewed leader: %+v", got)
		}
		if got.ExpiresAt.After(time.Now().Add(req.TTL)) || got.UpdatedAt.After(time.Now()) {
			t.Fatalf("standby overestimated lease timing: %+v", got)
		}
	}
	waitReq := objstore.LeaseRequest{Name: req.Name, Holder: "standby", TTL: req.TTL}
	checkObserved(standby.AcquireLease(ctx, waitReq))
	waitReq.Token = first.Token
	checkObserved(standby.RenewLease(ctx, waitReq))
	stale := req
	stale.Token--
	checkObserved(standby.RenewLease(ctx, stale))
	if afterClusterRev, afterKeyRev := revision(); afterClusterRev != clusterRev || afterKeyRev != keyRev {
		t.Fatalf("renewal or observation emitted an MVCC write: cluster %d -> %d; key %d -> %d", clusterRev, afterClusterRev, keyRev, afterKeyRev)
	}
	if err := leader.ReleaseLease(ctx, req); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := standby.RenewLease(ctx, waitReq); ok || !errors.Is(err, objstore.ErrNotFound) || got.Token != 0 {
		t.Fatalf("released term reported as current: %+v %t %v", got, ok, err)
	}
}

func TestNamedLeaseRenewalAvoidsUnchangedMetadataWrites(t *testing.T) {
	ctx := t.Context()
	cluster := etcdtest.StartCluster(t, 1)
	s, _, prefix := etcdtest.OpenIsolatedStore(t, cluster.Endpoints(), "/renewal")
	observer := etcd.New(s.Client(), prefix)
	req := objstore.LeaseRequest{Name: "coordinator", Holder: "worker", Metadata: "stable", TTL: 8 * time.Second}
	first, ok, err := s.AcquireLease(ctx, req)
	if err != nil || !ok {
		t.Fatalf("acquire: %v, %v", ok, err)
	}
	req.Token = first.Token
	rev := func() int64 {
		t.Helper()
		r, err := s.Client().Get(ctx, prefix+"/leases/coordinator")
		if err != nil || len(r.Kvs) != 1 {
			t.Fatalf("read lease revision: %v", err)
		}
		return r.Kvs[0].ModRevision
	}
	beforeRev := rev()
	before, err := observer.GetLease(ctx, req.Name)
	if err != nil {
		t.Fatal(err)
	}
	// Wait until native TTL has actually dropped by at least one second.
	// No assumption about exact wall-clock scheduling at the server.
	time.Sleep(1200 * time.Millisecond)
	renewed, ok, err := s.RenewLease(ctx, req)
	if err != nil || !ok || renewed.Token != first.Token || renewed.Metadata != req.Metadata {
		t.Fatalf("renew: %+v, %t, %v", renewed, ok, err)
	}
	if afterRev := rev(); afterRev != beforeRev {
		t.Errorf("unchanged metadata caused MVCC put: %d -> %d", beforeRev, afterRev)
	}
	observed, err := observer.GetLease(ctx, req.Name)
	if err != nil || observed.Token != first.Token || !observed.ExpiresAt.After(before.ExpiresAt) {
		t.Fatalf("fresh adapter did not observe native renewal: before=%+v after=%+v err=%v", before, observed, err)
	}
	if observed.ExpiresAt.After(time.Now().Add(req.TTL)) || observed.UpdatedAt.After(time.Now()) {
		t.Fatalf("observer overestimated lease time: %+v", observed)
	}
	req.Metadata = "changed"
	if updated, ok, err := s.RenewLease(ctx, req); err != nil || !ok || updated.Token != first.Token || rev() <= beforeRev {
		t.Fatalf("metadata update not reflected durably: %+v %t %v", updated, ok, err)
	}
	if got, err := observer.GetLease(ctx, req.Name); err != nil || got.Metadata != req.Metadata {
		t.Fatalf("observed changed metadata: %+v %v", got, err)
	}
	next, ok, err := s.AcquireLease(ctx, req)
	if err != nil || !ok || next.Token <= first.Token {
		t.Fatalf("reacquire: %+v %t %v", next, ok, err)
	}
	latestRev := rev()
	if _, ok, err := s.RenewLease(ctx, req); err != nil || ok || rev() != latestRev {
		t.Fatalf("stale renewal mutated current term: %t %v", ok, err)
	}
	req.Token = next.Token
	if err := s.ReleaseLease(ctx, req); err != nil {
		t.Fatal(err)
	}
	if _, err := observer.GetLease(ctx, req.Name); !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("released lease: %v", err)
	}

	req.Name, req.TTL, req.Token = "expiring", time.Second, 0
	expiring, ok, err := s.AcquireLease(ctx, req)
	if err != nil || !ok {
		t.Fatalf("acquire expiring term: %t %v", ok, err)
	}
	req.Token = expiring.Token
	eventual, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, err := observer.GetLease(eventual, req.Name)
		if errors.Is(err, objstore.ErrNotFound) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ticker.C:
		case <-eventual.Done():
			t.Fatal("native expiry never became visible")
		}
	}
	if _, ok, err := s.RenewLease(ctx, req); ok || err != nil && !errors.Is(err, objstore.ErrNotFound) {
		t.Fatalf("expired native lease renewed: %t %v", ok, err)
	}
}
