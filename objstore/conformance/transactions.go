package conformance

import (
	"errors"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// RunTransactionConformance verifies atomic Apply, CheckOnly, Unconditional,
// rollback on conflict, and backend-native Fenced writes.
func RunTransactionConformance(t *testing.T, open func(*testing.T) Backend) {
	t.Helper()
	ctx := t.Context()
	b := open(t)

	kBundle := objstore.Key{Scope: "s1", Kind: "bundle", Name: "tls"}
	kReceipt := objstore.Key{Scope: "s1", Kind: "receipt", Name: "tls/node-1"}
	kOther := objstore.Key{Scope: "s1", Kind: "receipt", Name: "tls/node-2"}

	// Atomic create + check-only.
	rev1, err := b.Apply(ctx, []objstore.Change{
		{Object: objstore.Object{Key: kBundle, Data: []byte("bundle-v1")}},
		{Object: objstore.Object{Key: kReceipt, Data: []byte("served-v1")}},
	})
	if err != nil || rev1 <= 0 {
		t.Fatalf("Apply create = (%d, %v)", rev1, err)
	}

	// CheckOnly on kBundle + Put on kOther succeeds without mutating kBundle.
	rev2, err := b.Apply(ctx, []objstore.Change{
		{Object: objstore.Object{Key: kBundle, Revision: rev1}, CheckOnly: true},
		{Object: objstore.Object{Key: kOther, Data: []byte("served-v1")}},
	})
	if err != nil || rev2 <= rev1 {
		t.Fatalf("Apply CheckOnly = (%d, %v)", rev2, err)
	}
	gotBundle, err := b.Get(ctx, kBundle)
	if err != nil || gotBundle.Revision != rev1 {
		t.Fatalf("CheckOnly mutated bundle: %+v %v", gotBundle, err)
	}

	// Failed precondition rolls back the entire transaction atomically.
	_, err = b.Apply(ctx, []objstore.Change{
		{Object: objstore.Object{Key: kBundle, Revision: rev1 + 100}, CheckOnly: true},
		{Object: objstore.Object{Key: kReceipt, Revision: rev1, Data: []byte("should-not-commit")}},
	})
	if !errors.Is(err, objstore.ErrConflict) {
		t.Fatalf("stale Apply = %v, want ErrConflict", err)
	}
	gotRec, err := b.Get(ctx, kReceipt)
	if err != nil || string(gotRec.Data) != "served-v1" {
		t.Fatalf("failed Apply leaked mutation: %+v %v", gotRec, err)
	}

	// Fenced writes validate lease ownership atomically and expose holder Metadata.
	lease, ok, err := b.AcquireLease(ctx, objstore.LeaseRequest{
		Name:     "leader",
		Holder:   "node-a",
		Metadata: `{"replica":"node-a"}`,
		TTL:      30 * time.Second,
	})
	if err != nil || !ok {
		t.Fatalf("AcquireLease = (%+v, %v, %v)", lease, ok, err)
	}
	fencedA := b.Fenced(objstore.StaticFence("leader", "node-a", lease.Token))
	fencedStale := b.Fenced(objstore.StaticFence("leader", "node-b", lease.Token))

	if _, err := fencedA.Put(ctx, objstore.Object{Key: kReceipt, Revision: rev1, Data: []byte("applied-v1")}); err != nil {
		t.Fatalf("valid fenced Put: %v", err)
	}
	_, err = fencedStale.Apply(ctx, []objstore.Change{
		{Object: objstore.Object{Key: kOther}, Unconditional: true, Delete: true},
	})
	if !objstore.IsNotFenced(err) || !errors.Is(err, objstore.ErrConflict) {
		t.Fatalf("stale fenced Apply = %v, want FenceError", err)
	}
	if meta, ok := objstore.FenceMetadata(err); !ok || meta != `{"replica":"node-a"}` {
		t.Fatalf("FenceMetadata = (%q, %v)", meta, ok)
	}

	// Empty Apply returns non-negative current revision without error.
	if emptyRev, err := b.Apply(ctx, nil); err != nil || emptyRev < rev2 {
		t.Fatalf("Apply(nil) = (%d, %v), want >= %d", emptyRev, err, rev2)
	}

	// Fenced object lease operations and empty DeleteBatch reject stale leaders.
	leaseID, err := fencedA.GrantLease(ctx, 2*time.Second)
	if err != nil {
		t.Fatalf("fencedA.GrantLease: %v", err)
	}
	t.Cleanup(func() { _ = b.RevokeLease(ctx, leaseID) })
	if err := fencedStale.KeepAlive(ctx, leaseID); !objstore.IsNotFenced(err) {
		t.Fatalf("stale fenced KeepAlive = %v, want FenceError", err)
	}
	if _, err := fencedStale.GrantLease(ctx, time.Second); !objstore.IsNotFenced(err) {
		t.Fatalf("stale fenced GrantLease = %v, want FenceError", err)
	}
	if err := fencedStale.RevokeLease(ctx, leaseID); !objstore.IsNotFenced(err) {
		t.Fatalf("stale fenced RevokeLease = %v, want FenceError", err)
	}
	if _, err := fencedStale.DeleteBatch(ctx, nil); !objstore.IsNotFenced(err) {
		t.Fatalf("stale fenced empty DeleteBatch = %v, want FenceError", err)
	}
}
