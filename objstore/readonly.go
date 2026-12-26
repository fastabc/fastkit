package objstore

import (
	"context"
	"errors"
	"time"
)

// ErrReadOnly is returned when a mutating object or lease operation is invoked
// against a read-only Store or LeaseStore view.
var ErrReadOnly = errors.New("objstore: store is read-only")

type readOnlyMarker interface {
	isReadOnly() bool
}

// IsReadOnly reports whether st or any layer in its Unwrapper chain enforces
// read-only access.
func IsReadOnly(st Store) bool {
	for range maxUnwrapDepth {
		if st == nil {
			return false
		}
		if m, ok := st.(readOnlyMarker); ok && m.isReadOnly() {
			return true
		}
		u, ok := st.(Unwrapper)
		if !ok {
			return false
		}
		next := u.Unwrap()
		if next == st {
			return false
		}
		st = next
	}
	return false
}

// NewReadOnly returns a read-only view over inner. Read operations (Get, List,
// ListMeta, View, Watch, WatchFrom) and pure CheckOnly Apply batches are
// forwarded; all object and lease mutations fail closed with ErrReadOnly.
// Callers retain ownership of inner's lifecycle.
func NewReadOnly(inner Store) Store {
	if inner == nil {
		return nil
	}
	if _, ok := inner.(*readOnlyStore); ok {
		return inner
	}
	return &readOnlyStore{inner: inner}
}

type readOnlyStore struct {
	inner Store
}

var (
	_ Store              = (*readOnlyStore)(nil)
	_ MetaLister         = (*readOnlyStore)(nil)
	_ TransactionLimiter = (*readOnlyStore)(nil)
	_ ResumeWatcher      = (*readOnlyStore)(nil)
	_ Unwrapper          = (*readOnlyStore)(nil)
	_ readOnlyMarker     = (*readOnlyStore)(nil)
)

func (*readOnlyStore) isReadOnly() bool                { return true }
func (r *readOnlyStore) Unwrap() Store                 { return r.inner }
func (r *readOnlyStore) Fenced(FenceTokenSource) Store { return r }

func (r *readOnlyStore) Get(ctx context.Context, key Key) (Object, error) {
	return r.inner.Get(ctx, key)
}

func (r *readOnlyStore) List(ctx context.Context, rng Range) ([]Object, error) {
	return r.inner.List(ctx, rng)
}

func (r *readOnlyStore) ListMeta(ctx context.Context, rng Range) ([]ObjectMeta, error) {
	return ListMeta(ctx, r.inner, rng)
}

func (r *readOnlyStore) View(ctx context.Context, ranges []Range) (View, error) {
	return r.inner.View(ctx, ranges)
}

func (r *readOnlyStore) Watch(ctx context.Context, ranges ...Range) (<-chan RevisionBatch, error) {
	return r.inner.Watch(ctx, ranges...)
}

func (r *readOnlyStore) WatchFrom(ctx context.Context, afterRevision int64, ranges ...Range) (<-chan RevisionBatch, error) {
	return WatchFrom(ctx, r.inner, afterRevision, ranges...)
}

func (r *readOnlyStore) MaxTransactionChanges() int {
	return MaxTransactionChanges(r.inner)
}

// Apply permits empty batches and pure CheckOnly read-set assertions while
// rejecting any mutating Change with ErrReadOnly.
func (r *readOnlyStore) Apply(ctx context.Context, changes []Change) (int64, error) {
	if err := ValidateChanges(changes); err != nil {
		return 0, err
	}
	if len(changes) == 0 {
		return 0, nil
	}
	for _, ch := range changes {
		if !ch.CheckOnly || ch.Delete || ch.Unconditional {
			return 0, ErrReadOnly
		}
	}
	return r.inner.Apply(ctx, changes)
}

func (*readOnlyStore) Put(context.Context, Object) (Object, error)        { return Object{}, ErrReadOnly }
func (*readOnlyStore) Create(context.Context, Object) (Object, error)     { return Object{}, ErrReadOnly }
func (*readOnlyStore) Delete(context.Context, Key) error                  { return ErrReadOnly }
func (*readOnlyStore) DeleteIfRevision(context.Context, Key, int64) error { return ErrReadOnly }
func (*readOnlyStore) DeleteBatch(context.Context, []Key) (int, error)    { return 0, ErrReadOnly }
func (*readOnlyStore) GrantLease(context.Context, time.Duration) (LeaseID, error) {
	return 0, ErrReadOnly
}
func (*readOnlyStore) KeepAlive(context.Context, LeaseID) error   { return ErrReadOnly }
func (*readOnlyStore) RevokeLease(context.Context, LeaseID) error { return ErrReadOnly }
func (*readOnlyStore) PutWithLease(context.Context, Object, LeaseID) (Object, error) {
	return Object{}, ErrReadOnly
}
func (*readOnlyStore) CreateWithLease(context.Context, Object, LeaseID) (Object, error) {
	return Object{}, ErrReadOnly
}

type readOnlyLeaseStore struct {
	inner LeaseStore
}

func wrapReadOnlyLeaseStore(ls LeaseStore) LeaseStore {
	if ls == nil {
		return nil
	}
	if _, ok := ls.(readOnlyLeaseStore); ok {
		return ls
	}
	return readOnlyLeaseStore{inner: ls}
}

func (r readOnlyLeaseStore) GetLease(ctx context.Context, name string) (Lease, error) {
	return r.inner.GetLease(ctx, name)
}

func (readOnlyLeaseStore) AcquireLease(context.Context, LeaseRequest) (Lease, bool, error) {
	return Lease{}, false, ErrReadOnly
}

func (readOnlyLeaseStore) RenewLease(context.Context, LeaseRequest) (Lease, bool, error) {
	return Lease{}, false, ErrReadOnly
}

func (readOnlyLeaseStore) ReleaseLease(context.Context, LeaseRequest) error {
	return ErrReadOnly
}
