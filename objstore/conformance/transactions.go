package conformance

import (
	"context"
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
	if !errors.Is(err, objstore.ErrConflict) || objstore.IsFenceRejected(err) {
		t.Fatalf("stale Apply = %v, want a revision conflict, not a fence rejection", err)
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
	if !objstore.IsFenceRejected(err) || !errors.Is(err, objstore.ErrConflict) {
		t.Fatalf("stale fenced Apply = %v, want FenceError", err)
	}
	if meta, ok := objstore.FenceMetadata(err); !ok || meta != `{"replica":"node-a"}` {
		t.Fatalf("FenceMetadata = (%q, %v)", meta, ok)
	}

	// A rejected fence is also a conflict, but must never trigger a CAS retry.
	attempts := 0
	_, err = objstore.UpdateJSON[int](ctx, fencedStale, objstore.Key{Scope: "s1", Kind: "receipt", Name: "rejected"}, 3, func(*int, bool) error {
		attempts++
		return nil
	})
	if !objstore.IsFenceRejected(err) || attempts != 1 {
		t.Fatalf("UpdateJSON with stale fence = %v after %d attempts, want one fence rejection", err, attempts)
	}
	remaining, err := b.Get(ctx, kOther)
	if err != nil || string(remaining.Data) != "served-v1" {
		t.Fatalf("rejected fenced delete affected existing record: %+v, %v", remaining, err)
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
	if err := fencedStale.KeepAlive(ctx, leaseID); !objstore.IsFenceRejected(err) {
		t.Fatalf("stale fenced KeepAlive = %v, want FenceError", err)
	}
	if _, err := fencedStale.GrantLease(ctx, time.Second); !objstore.IsFenceRejected(err) {
		t.Fatalf("stale fenced GrantLease = %v, want FenceError", err)
	}
	if err := fencedStale.RevokeLease(ctx, leaseID); !objstore.IsFenceRejected(err) {
		t.Fatalf("stale fenced RevokeLease = %v, want FenceError", err)
	}
	if _, err := fencedStale.DeleteBatch(ctx, nil); !objstore.IsFenceRejected(err) {
		t.Fatalf("stale fenced empty DeleteBatch = %v, want FenceError", err)
	}

	runLeasedApplyConformance(t, b, fencedA, fencedStale)
}

func runLeasedApplyConformance(t *testing.T, b Backend, live, stale objstore.Store) {
	t.Helper()
	ctx := t.Context()
	anchor, err := b.Create(ctx, objstore.Object{Key: objstore.Key{Scope: "lease-apply", Kind: "bundle", Name: "anchor"}, Data: []byte("anchor")})
	if err != nil {
		t.Fatal(err)
	}
	one, err := live.GrantLease(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	two, err := live.GrantLease(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := live.GrantLease(ctx, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err = live.RevokeLease(ctx, expired); err != nil {
		t.Fatal(err)
	}
	makeObj := func(name string, id objstore.LeaseID) objstore.Object {
		return objstore.Object{Key: objstore.Key{Scope: "lease-apply", Kind: "bundle", Name: name}, Lease: id, Data: []byte(name)}
	}
	x, y, z, permanent := makeObj("x", one), makeObj("y", two), makeObj("z", one), makeObj("permanent", 0)
	check := objstore.Change{Object: objstore.Object{Key: anchor.Key, Revision: anchor.Revision}, CheckOnly: true}
	batch := []objstore.Change{check, {Object: x}, {Object: y}, {Object: z}, {Object: permanent}}
	if _, err := stale.Apply(ctx, batch); !objstore.IsFenceRejected(err) {
		t.Fatalf("stale lease transaction: %v", err)
	}
	badCheck := check
	badCheck.Object.Revision++
	if _, err := live.Apply(ctx, []objstore.Change{{Object: x}, badCheck}); !errors.Is(err, objstore.ErrConflict) {
		t.Fatalf("stale check: %v", err)
	}
	missing := makeObj("missing", expired)
	if _, err := live.Apply(ctx, []objstore.Change{{Object: x}, {Object: missing}}); !errors.Is(err, objstore.ErrLeaseNotFound) {
		t.Fatalf("missing lease: %v", err)
	}
	for _, o := range []objstore.Object{x, missing} {
		if _, err := b.Get(ctx, o.Key); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("failed leased batch changed %s: %v", o.Key.Name, err)
		}
	}
	rev, err := live.Apply(ctx, batch)
	if err != nil || rev <= anchor.Revision {
		t.Fatalf("atomic leased apply: %d %v", rev, err)
	}
	for _, o := range []objstore.Object{x, y, z, permanent} {
		got, err := b.Get(ctx, o.Key)
		if err != nil || got.Lease != o.Lease || got.Revision != rev || string(got.Data) != string(o.Data) {
			t.Fatalf("bound object %s: %+v %v", o.Key.Name, got, err)
		}
	}
	// A mutation may rebind or explicitly detach a previously leased object.
	x.Lease, x.Revision = two, rev
	z.Lease, z.Revision = 0, rev
	if _, err := live.Apply(ctx, []objstore.Change{{Object: x}, {Object: z}}); err != nil {
		t.Fatal(err)
	}
	if err := live.RevokeLease(ctx, one); err != nil {
		t.Fatal(err)
	}
	for _, o := range []objstore.Object{x, y, z, permanent} {
		got, err := b.Get(ctx, o.Key)
		if err != nil || got.Lease != o.Lease {
			t.Fatalf("wrong lease revoked %s: %+v %v", o.Key.Name, got, err)
		}
	}
	if err := live.RevokeLease(ctx, two); err != nil {
		t.Fatal(err)
	}
	for _, o := range []objstore.Object{x, y} {
		if _, err := b.Get(ctx, o.Key); !errors.Is(err, objstore.ErrNotFound) {
			t.Fatalf("revoked object %s: %v", o.Key.Name, err)
		}
	}
	for _, o := range []objstore.Object{z, permanent, anchor} {
		if _, err := b.Get(ctx, o.Key); err != nil {
			t.Fatalf("unbound object %s lost: %v", o.Key.Name, err)
		}
	}

	expiring, err := live.GrantLease(ctx, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	expiringObject := makeObj("expires", expiring)
	if _, err := live.Apply(ctx, []objstore.Change{{Object: expiringObject}}); err != nil {
		t.Fatal(err)
	}
	deadline, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, err := b.Get(deadline, expiringObject.Key)
		if errors.Is(err, objstore.ErrNotFound) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ticker.C:
		case <-deadline.Done():
			t.Fatal("leased Apply object never expired")
		}
	}
	if _, err := live.Apply(ctx, []objstore.Change{{Object: expiringObject}}); !errors.Is(err, objstore.ErrLeaseNotFound) {
		t.Fatalf("expired lease reused: %v", err)
	}
}
