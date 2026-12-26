// Package conformance provides reusable behavioral conformance suites for
// objstore.Store, objstore.MetaLister, and objstore.LeaseStore backends.
package conformance

import (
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
	t.Run("Leases", func(t *testing.T) {
		RunLeaseConformance(t, open, opts)
	})
	t.Run("ReadOnlyAndWrappers", func(t *testing.T) {
		RunReadOnlyConformance(t, open)
	})
}
