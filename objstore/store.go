package objstore

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"sort"
	"strings"
	"time"
)

// DefaultScope is used when an Object Key omits Scope. Do not normalize Range
// selectors: an empty Range.Scope matches all scopes.
const DefaultScope = "default"

var (
	// ErrNotFound indicates the requested object or lease does not exist.
	ErrNotFound = errors.New("objstore: not found")

	// ErrInvalidRange indicates a negative limit or a read projection used for a watch.
	ErrInvalidRange = errors.New("objstore: invalid range options")

	// ErrInvalidKey indicates an empty Kind/Name or disallowed control characters in Key.
	ErrInvalidKey = errors.New("objstore: invalid key")

	// ErrConflict indicates a version mismatch, duplicate create, or fence rejection.
	ErrConflict = errors.New("objstore: conflict")

	// ErrCommitUncertain indicates a write became visible or hit disk, but
	// directory durability could not be confirmed. Reconcile before retrying.
	ErrCommitUncertain = errors.New("objstore: commit durability uncertain")

	// ErrLeaseNotFound indicates an object lease does not exist or has expired.
	ErrLeaseNotFound = errors.New("objstore: lease not found")

	// ErrInvalidLeaseTTL indicates a non-positive lease TTL.
	ErrInvalidLeaseTTL = errors.New("objstore: invalid lease ttl")

	// ErrInvalidLeaseRequest indicates a missing or malformed lease Name or Holder.
	ErrInvalidLeaseRequest = errors.New("objstore: invalid lease request")

	// ErrTransactionTooLarge indicates Apply exceeded the backend's atomic limit.
	ErrTransactionTooLarge = errors.New("objstore: transaction exceeds backend limit")

	// ErrFenceRejected indicates a write was rejected by lease fencing.
	ErrFenceRejected = errors.New("objstore: fence rejected")
)

const maxKeyComponentBytes = 512

// Key identifies one versioned object in a scope, kind (collection), and name.
type Key struct {
	Scope string
	Kind  string
	Name  string
}

// Normalized replaces an empty Scope with DefaultScope.
func (k Key) Normalized() Key {
	if k.Scope == "" {
		k.Scope = DefaultScope
	}
	return k
}

// Validate checks that k (after Scope normalization) has non-empty Scope, Kind,
// and Name within length bounds and free of ASCII control characters.
func (k Key) Validate() error {
	norm := k.Normalized()
	if norm.Scope == "" || norm.Kind == "" || norm.Name == "" {
		return ErrInvalidKey
	}
	for _, part := range [...]string{norm.Scope, norm.Kind, norm.Name} {
		if len(part) > maxKeyComponentBytes {
			return ErrInvalidKey
		}
		for i := range len(part) {
			if part[i] < 0x20 || part[i] == 0x7f {
				return ErrInvalidKey
			}
		}
	}
	return nil
}

// ObjectMeta holds lightweight metadata for zero-decryption change detection.
type ObjectMeta struct {
	Key       Key
	Revision  int64
	UpdatedAt time.Time
	Labels    map[string]string
	Lease     LeaseID `json:"lease,omitempty"`
}

// Clone returns an isolated copy of Labels.
func (m ObjectMeta) Clone() ObjectMeta {
	m.Labels = maps.Clone(m.Labels)
	return m
}

// Object is an opaque stored versioned record.
type Object struct {
	Key       Key
	Revision  int64
	UpdatedAt time.Time
	Data      []byte
	Labels    map[string]string
	Lease     LeaseID `json:"lease,omitempty"`
}

// Meta extracts lightweight ObjectMeta without copying Data.
func (o Object) Meta() ObjectMeta {
	return ObjectMeta{
		Key:       o.Key,
		Revision:  o.Revision,
		UpdatedAt: o.UpdatedAt,
		Labels:    maps.Clone(o.Labels),
		Lease:     o.Lease,
	}
}

// Clone gives the caller exclusive ownership of Data and Labels.
func (o Object) Clone() Object {
	o.Data = append([]byte(nil), o.Data...)
	o.Labels = maps.Clone(o.Labels)
	return o
}

// Range selects objects by scope, kind, and optional name prefix.
// An empty selector matches all values on that dimension. Limit and KeysOnly
// apply to List, ListMeta and each range in View, never to Watch or Follow.
// Results are ordered by Scope, Kind, Name before Limit is applied.
type Range struct {
	Scope      string
	Kind       string
	NamePrefix string
	// Limit caps returned matches after ordering. Zero is unlimited and negative
	// is invalid. A backend may still scan all candidates.
	Limit int
	// KeysOnly returns Key and Revision; Data, Labels, Lease and UpdatedAt
	// are omitted. It avoids reading/decrypting stored payloads when supported.
	KeysOnly bool
}

// Validate checks read options. Selectors keep their existing wildcard semantics.
func (r Range) Validate() error {
	if r.Limit < 0 {
		return ErrInvalidRange
	}
	return nil
}

// ValidateWatchRanges rejects partial read projections for a continuous watch.
func ValidateWatchRanges(ranges []Range) error {
	for _, r := range ranges {
		if r.Limit != 0 || r.KeysOnly {
			return ErrInvalidRange
		}
	}
	return nil
}

// Matches reports whether k falls within r.
func (r Range) Matches(k Key) bool {
	return (r.Scope == "" || r.Scope == k.Scope) &&
		(r.Kind == "" || r.Kind == k.Kind) &&
		(r.NamePrefix == "" || strings.HasPrefix(k.Name, r.NamePrefix))
}

// View holds copies of objects read consistently at one authoritative Revision.
type View struct {
	Revision int64
	Objects  map[Range][]Object
}

// Change describes one precondition or mutation inside an atomic Apply call.
// Revision zero requires absence (create) unless Unconditional is set.
// Deletion requires positive Revision unless Unconditional is set.
// CheckOnly compares Revision atomically without mutating the object.
// A put mutation binds Object.Lease to a live object lease, or detaches it
// when zero. Binding, optimistic preconditions, and the put share one atomic
// transaction. Delete and CheckOnly require Object.Lease to be zero.
type Change struct {
	Object        Object
	Delete        bool
	CheckOnly     bool
	Unconditional bool
}

// ValidateChanges rejects ambiguous, invalid-key, or unsupported Apply requests.
func ValidateChanges(changes []Change) error {
	seen := make(map[Key]bool, len(changes))
	for _, ch := range changes {
		if err := ch.Object.Key.Validate(); err != nil {
			return err
		}
		key := ch.Object.Key.Normalized()
		if seen[key] || ch.Object.Revision < 0 || ch.Object.Lease < 0 || ((ch.Delete || ch.CheckOnly) && ch.Object.Lease != 0) {
			return ErrConflict
		}
		if ch.CheckOnly && (ch.Delete || ch.Unconditional) {
			return ErrConflict
		}
		if ch.Unconditional && ch.Object.Revision != 0 {
			return ErrConflict
		}
		if !ch.Unconditional && ch.Delete && ch.Object.Revision == 0 {
			return ErrConflict
		}
		seen[key] = true
	}
	return nil
}

// Store is the unified, atomic, versioned object storage contract implemented
// by memory, file (snapshot and WAL), bbolt and etcd. The encrypted wrapper
// adds envelope encryption to an existing Store.
type Store interface {
	Get(ctx context.Context, key Key) (Object, error)
	List(ctx context.Context, r Range) ([]Object, error)
	View(ctx context.Context, ranges []Range) (View, error)

	Put(ctx context.Context, obj Object) (Object, error)
	Create(ctx context.Context, obj Object) (Object, error)
	Delete(ctx context.Context, key Key) error
	DeleteIfRevision(ctx context.Context, key Key, rev int64) error
	DeleteBatch(ctx context.Context, keys []Key) (int, error)

	Apply(ctx context.Context, changes []Change) (int64, error)
	Watch(ctx context.Context, ranges ...Range) (<-chan RevisionBatch, error)

	GrantLease(ctx context.Context, ttl time.Duration) (LeaseID, error)
	KeepAlive(ctx context.Context, id LeaseID) error
	RevokeLease(ctx context.Context, id LeaseID) error
	PutWithLease(ctx context.Context, obj Object, lease LeaseID) (Object, error)
	CreateWithLease(ctx context.Context, obj Object, lease LeaseID) (Object, error)

	Fenced(source FenceTokenSource) Store
}

// MetaLister is an optional fast path returning metadata without copying or
// decrypting Object.Data.
type MetaLister interface {
	ListMeta(ctx context.Context, r Range) ([]ObjectMeta, error)
}

// ListMeta uses st's MetaLister fast path when implemented, falling back to
// List and stripping Data.
func ListMeta(ctx context.Context, st Store, r Range) ([]ObjectMeta, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if ml, ok := st.(MetaLister); ok {
		return ml.ListMeta(ctx, r)
	}
	objs, err := st.List(ctx, r)
	if err != nil {
		return nil, err
	}
	out := make([]ObjectMeta, len(objs))
	for i, obj := range objs {
		if r.KeysOnly {
			out[i] = ObjectMeta{Key: obj.Key, Revision: obj.Revision}
		} else {
			out[i] = obj.Meta()
		}
	}
	return out, nil
}

// TransactionLimiter reports the maximum Change entries supported in one
// atomic Apply call (excluding any implicit fence compare). Zero means unbounded.
type TransactionLimiter interface {
	MaxTransactionChanges() int
}

// MaxTransactionChanges returns the tightest non-zero transaction limit across
// st and its Unwrapper chain, or 0 when no layer enforces a limit.
func MaxTransactionChanges(st Store) int {
	limit := 0
	for range maxUnwrapDepth {
		if st == nil {
			break
		}
		if l, ok := st.(TransactionLimiter); ok {
			if n := l.MaxTransactionChanges(); n > 0 && (limit == 0 || n < limit) {
				limit = n
			}
		}
		u, ok := st.(Unwrapper)
		if !ok {
			break
		}
		st = u.Unwrap()
	}
	return limit
}

// SortObjects orders objects deterministically by Scope, Kind, and Name.
func SortObjects(objects []Object) {
	sort.Slice(objects, func(i, j int) bool {
		return lessKey(objects[i].Key, objects[j].Key)
	})
}

// SortObjectMeta orders metadata records deterministically by Scope, Kind, Name.
func SortObjectMeta(items []ObjectMeta) {
	sort.Slice(items, func(i, j int) bool {
		return lessKey(items[i].Key, items[j].Key)
	})
}

func lessKey(a, b Key) bool {
	if a.Scope != b.Scope {
		return a.Scope < b.Scope
	}
	if a.Kind != b.Kind {
		return a.Kind < b.Kind
	}
	return a.Name < b.Name
}

// UpdateJSON retries a JSON read-modify-write on version conflicts. Creation is
// atomic. A FenceError returns immediately without retrying. Updates use
// ordinary Put, detaching any existing object lease. To retain a binding,
// use a revision-checked PutWithLease with the observed LeaseID instead.
func UpdateJSON[T any](ctx context.Context, st Store, key Key, attempts int, fn func(*T, bool) error) (Object, error) {
	for range attempts {
		if err := ctx.Err(); err != nil {
			return Object{}, err
		}
		obj, err := st.Get(ctx, key)
		exists := err == nil
		if err != nil && !errors.Is(err, ErrNotFound) {
			return Object{}, err
		}
		var value T
		if exists {
			if err := json.Unmarshal(obj.Data, &value); err != nil {
				return Object{}, err
			}
		}
		if err := fn(&value, exists); err != nil {
			return Object{}, err
		}
		obj.Key = key
		obj.Data, err = json.Marshal(value)
		if err != nil {
			return Object{}, err
		}
		var saved Object
		if exists {
			saved, err = st.Put(ctx, obj)
		} else {
			saved, err = st.Create(ctx, obj)
		}
		if errors.Is(err, ErrConflict) && !IsFenceRejected(err) {
			continue
		}
		return saved, err
	}
	return Object{}, ErrConflict
}
