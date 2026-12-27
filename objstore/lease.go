package objstore

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// LeaseID identifies a TTL-scoped object lease whose bound objects are
// atomically deleted when revoked or expired. Zero means unbound.
type LeaseID int64

// Lease is a generic active-passive leadership/coordination lease record.
// Metadata is opaque to objstore (e.g. a domain may encode leader addresses).
type Lease struct {
	Name      string
	Holder    string
	Metadata  string
	Token     int64
	ExpiresAt time.Time
	UpdatedAt time.Time
}

// LeaseRequest carries one lease acquisition, renewal, or release attempt.
type LeaseRequest struct {
	Name     string
	Holder   string
	Metadata string
	Token    int64
	TTL      time.Duration
	Now      time.Time
}

// EffectiveTime returns Now in UTC, defaulting to time.Now().UTC().
func (r LeaseRequest) EffectiveTime() time.Time {
	if r.Now.IsZero() {
		return time.Now().UTC()
	}
	return r.Now.UTC()
}

// Validate checks Name, Holder, and positive TTL for AcquireLease / RenewLease.
func (r LeaseRequest) Validate() error {
	if err := r.ValidateIdentity(); err != nil {
		return err
	}
	if r.TTL <= 0 {
		return ErrInvalidLeaseTTL
	}
	return nil
}

// ValidateIdentity checks Name and Holder for lease operations (including ReleaseLease).
func (r LeaseRequest) ValidateIdentity() error {
	if r.Name == "" || r.Holder == "" {
		return ErrInvalidLeaseRequest
	}
	for _, part := range [...]string{r.Name, r.Holder} {
		if len(part) > maxKeyComponentBytes {
			return ErrInvalidLeaseRequest
		}
		for i := range len(part) {
			if part[i] < 0x20 || part[i] == 0x7f {
				return ErrInvalidLeaseRequest
			}
		}
	}
	return nil
}

// LeaseStore coordinates named distributed leadership leases.
// RenewLease must reject expired leases; reacquisition issues a higher token.
type LeaseStore interface {
	GetLease(ctx context.Context, name string) (Lease, error)
	AcquireLease(ctx context.Context, req LeaseRequest) (Lease, bool, error)
	RenewLease(ctx context.Context, req LeaseRequest) (Lease, bool, error)
	ReleaseLease(ctx context.Context, req LeaseRequest) error
}

// Unwrapper is implemented by Store wrappers (such as encrypted.Store) that
// delegate to an underlying Store.
type Unwrapper interface {
	Unwrap() Store
}

// Bound wrapper walks without comparing interfaces: a host may provide a value
// wrapper containing a slice or map, for which interface equality panics.
const maxUnwrapDepth = 32

// LeaseStoreOf inspects st and any wrapped Store chain via Unwrapper to find
// an underlying LeaseStore implementation. When any layer in the chain is
// read-only (see NewReadOnly / IsReadOnly), the returned LeaseStore permits
// GetLease for read-only inspection while rejecting AcquireLease, RenewLease,
// and ReleaseLease with ErrReadOnly.
func LeaseStoreOf(st Store) (LeaseStore, bool) {
	var candidate LeaseStore
	readOnly := false
	for range maxUnwrapDepth {
		if st == nil {
			return nil, false
		}
		if m, ok := st.(readOnlyMarker); ok && m.isReadOnly() {
			readOnly = true
		}
		if candidate == nil {
			candidate, _ = st.(LeaseStore)
		}
		if readOnly && candidate != nil {
			return wrapReadOnlyLeaseStore(candidate), true
		}
		u, ok := st.(Unwrapper)
		if !ok {
			return candidate, candidate != nil
		}
		st = u.Unwrap()
	}
	// Never expose writable leases through an unknown or cyclic inner chain.
	return nil, false
}

// FenceToken identifies a lease term required to authorize fenced writes.
type FenceToken struct {
	Name   string
	Holder string
	Token  int64
}

// FenceTokenSource resolves the active FenceToken for one write operation.
type FenceTokenSource func(context.Context) FenceToken

// StaticFence returns a FenceTokenSource pinned to a fixed lease term.
func StaticFence(name, holder string, token int64) FenceTokenSource {
	t := FenceToken{Name: name, Holder: holder, Token: token}
	return func(context.Context) FenceToken { return t }
}

// FenceError reports a fencing rejection while carrying the current holder's
// opaque Metadata. It unwraps to both ErrConflict and ErrFenceRejected.
type FenceError struct {
	Metadata string
}

func (e *FenceError) Error() string {
	if e == nil || e.Metadata == "" {
		return ErrFenceRejected.Error()
	}
	return fmt.Sprintf("%s: holder metadata %s", ErrFenceRejected, e.Metadata)
}

func (*FenceError) Unwrap() []error { return []error{ErrConflict, ErrFenceRejected} }

// IsFenceRejected reports whether err represents a fencing rejection.
func IsFenceRejected(err error) bool {
	return errors.Is(err, ErrFenceRejected)
}

// FenceMetadata extracts the current holder's Metadata from a FenceError.
func FenceMetadata(err error) (string, bool) {
	var fe *FenceError
	if !errors.As(err, &fe) || fe.Metadata == "" {
		return "", false
	}
	return fe.Metadata, true
}
