// Package conformance provides reusable behavioral conformance suites for
// objstore.Store, objstore.MetaLister, and objstore.LeaseStore backends.
package conformance

import (
	"errors"
	"testing"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// Backend combines the two core storage contracts exercised by conformance suites.
type Backend interface {
	objstore.Store
	objstore.LeaseStore
}

// Options configures optional sub-suites in RunBackend.
type Options struct {
	// ObjectLeaseTTL configures TTL used to test object-lease expiry (default 80ms;
	// set < 0 to skip object-lease expiry subtests).
	ObjectLeaseTTL time.Duration
	// ServerSideLeaseExpiry skips client-clock time-travel checks when the
	// backend enforces lease TTLs using server wall clock (such as etcd).
	ServerSideLeaseExpiry bool
}

// RunBackend executes all standard conformance sub-suites against a backend.
func RunBackend(t *testing.T, open func(*testing.T) Backend, opts Options) {
	t.Helper()
	t.Run("ObjectsAndPrefix", func(t *testing.T) {
		RunObjectsConformance(t, func(t *testing.T) objstore.Store { return open(t) })
	})
	t.Run("TransactionsAndFencing", func(t *testing.T) {
		RunTransactionConformance(t, open)
	})
	t.Run("ViewAndWatch", func(t *testing.T) {
		RunViewAndWatchConformance(t, func(t *testing.T) objstore.Store { return open(t) })
	})
	t.Run("UpdateJSONDetachesLease", func(t *testing.T) {
		st := open(t)
		ctx := t.Context()
		id, err := st.GrantLease(ctx, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		k := objstore.Key{Kind: "cfg", Name: "counter"}
		if _, err := st.CreateWithLease(ctx, objstore.Object{Key: k, Data: []byte("1")}, id); err != nil {
			t.Fatal(err)
		}
		saved, err := objstore.UpdateJSON[int](ctx, st, k, 1, func(v *int, _ bool) error { *v++; return nil })
		if err != nil || saved.Lease != 0 {
			t.Fatalf("lease after update: %d, %v", saved.Lease, err)
		}
		if err := st.RevokeLease(ctx, id); err != nil {
			t.Fatal(err)
		}
		if got, err := st.Get(ctx, k); err != nil || got.Lease != 0 || string(got.Data) != "2" {
			t.Fatalf("after revoke: lease %d, %v", got.Lease, err)
		}
	})
	t.Run("RetiredObjectLeaseCannotAffectLaterGrant", func(t *testing.T) {
		var st objstore.Store = open(t) // Common consumer contract, not driver maintenance APIs.
		ctx := t.Context()
		oldID, err := st.GrantLease(ctx, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err = st.RevokeLease(ctx, oldID); err != nil {
			t.Fatal(err)
		}
		newID, err := st.GrantLease(ctx, time.Minute)
		if err != nil || newID == oldID {
			t.Fatalf("old=%d new=%d err=%v", oldID, newID, err)
		}
		if err = st.RevokeLease(ctx, oldID); !errors.Is(err, objstore.ErrLeaseNotFound) {
			t.Fatalf("stale revoke: %v", err)
		}
		if err = st.KeepAlive(ctx, newID); err != nil {
			t.Fatalf("current grant invalidated: %v", err)
		}
		if err = st.RevokeLease(ctx, newID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("Leases", func(t *testing.T) {
		RunLeaseConformance(t, open, opts)
	})
	t.Run("ReadOnlyAndWrappers", func(t *testing.T) {
		RunReadOnlyConformance(t, open)
	})
}
