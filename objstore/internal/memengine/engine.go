// Package memengine provides the shared in-memory object, lease, object-lease,
// transaction, view, metadata, and revision-watch engine backing objstore/memory
// and objstore/file.
package memengine

import (
	"container/heap"
	"errors"
	"os"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

const (
	defaultRecoveredLeaseTTL = 30 * time.Second
	defaultWatchBuffer       = 1024
	defaultWatchHistory      = 1024
)

// Options configures an Engine.
type Options struct {
	// Persist, when non-nil, runs while holding Engine's write lock before a
	// mutation becomes visible. snapshot lazily builds a full Snapshot only
	// when compacting. Returning nil or an error wrapping ErrCommitUncertain
	// keeps memory state (closing watches on ErrCommitUncertain). Any other
	// error rolls memory back.
	Persist func(Mutation, func() Snapshot) error
	// BeforeWriteLock, when non-nil, runs before acquiring Engine's write lock
	// on paths that may persist mutations (e.g. lease expiration). Read
	// fast-paths under RLock never invoke it.
	BeforeWriteLock func() func()
	// Warn optionally logs asynchronous lease-expiry interruptions.
	Warn func(msg string, err error)
	// WatchBuffer sets per-watcher channel capacity (default 1024).
	WatchBuffer int
	// WatchHistory sets how many recent revision batches are retained in memory
	// for ResumeWatcher.WatchFrom replay (default 1024).
	WatchHistory int
}

type scopeKindKey struct {
	scope string
	kind  string
}

type objectLease struct {
	id        objstore.LeaseID
	ttl       time.Duration
	expiresAt time.Time
	keys      map[objstore.Key]struct{}
	heapIdx   int
}

type revisionWatcher struct {
	ranges      []objstore.Range
	minRevision int64
	ch          chan objstore.RevisionBatch
	done        chan struct{}
}

// Engine implements objstore.Store, objstore.MetaLister, objstore.LeaseStore,
// and objstore.ResumeWatcher.
type Engine struct {
	mu                   sync.RWMutex
	closed               bool
	released             bool // Close runs backend cleanup even after a fatal halt
	version              int64
	logSeq               int64
	objects              map[objstore.Key]objstore.Object
	byScope              map[string]map[objstore.Key]struct{}
	byKind               map[string]map[objstore.Key]struct{}
	byScopeKind          map[scopeKindKey][]string // sorted object Names for O(log N + K) prefix scans
	leases               map[string]objstore.Lease
	objectLeases         map[objstore.LeaseID]*objectLease
	leaseHeap            leaseExpiryHeap
	persistedLeases      map[objstore.LeaseID]time.Duration
	nextLeaseID          int64
	leaseReservedThrough int64
	nextWatcherID        uint64
	watchers             map[uint64]revisionWatcher
	history              revisionRing
	droppedWatchEvents   int64
	earliestLeaseExpiry  time.Time
	leaseTimer           *time.Timer
	expiryErr            error
	expiryRetryAt        time.Time
	expiryBackoff        time.Duration

	persist         func(Mutation, func() Snapshot) error
	beforeWriteLock func() func()
	warn            func(string, error)
	watchBuffer     int
}

var (
	_ objstore.Store         = (*Engine)(nil)
	_ objstore.MetaLister    = (*Engine)(nil)
	_ objstore.LeaseStore    = (*Engine)(nil)
	_ objstore.ResumeWatcher = (*Engine)(nil)
)

// New constructs an empty Engine with opts.
func New(opts Options) *Engine {
	buf := opts.WatchBuffer
	if buf <= 0 {
		buf = defaultWatchBuffer
	}
	hist := opts.WatchHistory
	if hist <= 0 {
		hist = defaultWatchHistory
	}
	return &Engine{
		objects:         make(map[objstore.Key]objstore.Object),
		byScope:         make(map[string]map[objstore.Key]struct{}),
		byKind:          make(map[string]map[objstore.Key]struct{}),
		byScopeKind:     make(map[scopeKindKey][]string),
		leases:          make(map[string]objstore.Lease),
		objectLeases:    make(map[objstore.LeaseID]*objectLease),
		persistedLeases: make(map[objstore.LeaseID]time.Duration),
		watchers:        make(map[uint64]revisionWatcher),
		history:         newRevisionRing(hist),
		persist:         opts.Persist,
		beforeWriteLock: opts.BeforeWriteLock,
		warn:            opts.Warn,
		watchBuffer:     buf,
	}
}

// Lock acquires the write mutex for coordinated store maintenance.
func (e *Engine) Lock() { e.mu.Lock() }

// Unlock releases the write mutex.
func (e *Engine) Unlock() { e.mu.Unlock() }

// ClosedLocked reports whether Close has been called. Caller must hold Lock().
func (e *Engine) ClosedLocked() bool { return e.closed }

func (e *Engine) lockForWrite() func() {
	var releaseOuter func()
	if e.beforeWriteLock != nil {
		releaseOuter = e.beforeWriteLock()
	}
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		if releaseOuter != nil {
			releaseOuter()
		}
	}
}

// SnapshotLocked returns a deterministic Snapshot while holding e.mu.
func (e *Engine) SnapshotLocked() Snapshot {
	snap := CaptureLocked(e)
	SortSnapshot(snap)
	return snap
}

// CaptureLocked copies owned data and its WAL position under the engine lock.
// The caller can order this independent copy after releasing the lock.
func CaptureLocked(e *Engine) Snapshot {
	snap := Snapshot{Version: e.version, LogSeq: e.logSeq, LeaseReservedThrough: e.leaseReservedThrough}
	if len(e.objects) > 0 {
		snap.Objects = make([]objstore.Object, 0, len(e.objects))
		for _, obj := range e.objects {
			snap.Objects = append(snap.Objects, obj.Clone())
		}
	}
	if len(e.leases) > 0 {
		snap.Leases = make([]objstore.Lease, 0, len(e.leases))
		for _, l := range e.leases {
			snap.Leases = append(snap.Leases, l)
		}
	}
	if len(e.persistedLeases) > 0 {
		snap.ObjectLeases = make([]StoredObjectLease, 0, len(e.persistedLeases))
		for id, ttl := range e.persistedLeases {
			snap.ObjectLeases = append(snap.ObjectLeases, StoredObjectLease{ID: id, TTL: ttl})
		}
	}
	return snap
}

// SortSnapshot orders the private slices of a captured snapshot in place.
func SortSnapshot(snap Snapshot) {
	if len(snap.Objects) > 1 {
		objstore.SortObjects(snap.Objects)
	}
	if len(snap.Leases) > 1 {
		sort.Slice(snap.Leases, func(i, j int) bool { return snap.Leases[i].Name < snap.Leases[j].Name })
	}
	slices.SortFunc(snap.ObjectLeases, func(a, b StoredObjectLease) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
}

// Load populates the engine from a persisted Snapshot before serving traffic.
func (e *Engine) Load(snap Snapshot, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.load(snap, now, false)
}

// NewFrozen restores a read-only point-in-time image. Retain the persisted
// lease IDs and TTLs but never arm expiration, including on lazy read paths.
func NewFrozen(snap Snapshot) *Engine {
	e := New(Options{})
	e.load(snap, time.Time{}, true)
	return e
}

func (e *Engine) load(snap Snapshot, now time.Time, frozen bool) {
	e.leaseReservedThrough = snap.LeaseReservedThrough
	e.nextLeaseID = max(e.nextLeaseID, snap.LeaseReservedThrough)
	e.version = snap.Version
	e.logSeq = max(snap.LogSeq, snap.Version)
	e.history.reset(snap.Version)
	e.objects = make(map[objstore.Key]objstore.Object, len(snap.Objects))
	e.byScope = make(map[string]map[objstore.Key]struct{})
	e.byKind = make(map[string]map[objstore.Key]struct{})
	e.byScopeKind = make(map[scopeKindKey][]string)
	for _, obj := range snap.Objects {
		obj.Key = obj.Key.Normalized()
		cloned := obj.Clone()
		e.objects[obj.Key] = cloned
		sm := e.byScope[obj.Key.Scope]
		if sm == nil {
			sm = make(map[objstore.Key]struct{})
			e.byScope[obj.Key.Scope] = sm
		}
		sm[obj.Key] = struct{}{}
		km := e.byKind[obj.Key.Kind]
		if km == nil {
			km = make(map[objstore.Key]struct{})
			e.byKind[obj.Key.Kind] = km
		}
		km[obj.Key] = struct{}{}
		sk := scopeKindKey{scope: obj.Key.Scope, kind: obj.Key.Kind}
		e.byScopeKind[sk] = append(e.byScopeKind[sk], obj.Key.Name)
	}
	for sk, names := range e.byScopeKind {
		slices.Sort(names)
		e.byScopeKind[sk] = slices.Compact(names)
	}
	e.leases = make(map[string]objstore.Lease, len(snap.Leases))
	for _, l := range snap.Leases {
		e.leases[l.Name] = l
	}
	e.persistedLeases = make(map[objstore.LeaseID]time.Duration, len(snap.ObjectLeases))
	e.objectLeases = make(map[objstore.LeaseID]*objectLease, len(snap.ObjectLeases))
	e.leaseHeap = nil
	for _, persisted := range snap.ObjectLeases {
		if persisted.ID <= 0 {
			continue
		}
		if int64(persisted.ID) > e.nextLeaseID {
			e.nextLeaseID = int64(persisted.ID)
		}
		ttl := persisted.TTL
		if ttl <= 0 {
			ttl = defaultRecoveredLeaseTTL
		}
		e.persistedLeases[persisted.ID] = ttl
		if frozen {
			continue
		}
		lease := &objectLease{
			id:        persisted.ID,
			ttl:       ttl,
			expiresAt: now.Add(ttl),
			keys:      make(map[objstore.Key]struct{}),
			heapIdx:   -1,
		}
		e.objectLeases[persisted.ID] = lease
		e.leaseHeap = append(e.leaseHeap, lease)
	}
	if frozen {
		return
	}
	for _, obj := range e.objects {
		if obj.Lease <= 0 {
			continue
		}
		if int64(obj.Lease) > e.nextLeaseID {
			e.nextLeaseID = int64(obj.Lease)
		}
		lease, ok := e.objectLeases[obj.Lease]
		if !ok {
			lease = &objectLease{
				id:        obj.Lease,
				ttl:       defaultRecoveredLeaseTTL,
				expiresAt: now.Add(defaultRecoveredLeaseTTL),
				keys:      make(map[objstore.Key]struct{}),
				heapIdx:   -1,
			}
			e.objectLeases[obj.Lease] = lease
			e.leaseHeap = append(e.leaseHeap, lease)
		}
		lease.keys[obj.Key] = struct{}{}
	}
	for i, l := range e.leaseHeap {
		l.heapIdx = i
	}
	heap.Init(&e.leaseHeap)
	e.rescheduleLeaseTimerLocked(now)
}

// Close stops timers, invalidates watches, and invokes release under write lock.
func (e *Engine) Close(release func(Snapshot) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.released {
		return nil
	}
	e.released = true
	HaltLocked(e)
	if release != nil {
		return release(e.SnapshotLocked())
	}
	return nil
}

// HaltLocked stops all operations and invalidates watches without running the
// backend's Close cleanup. The caller holds the engine write lock.
func HaltLocked(e *Engine) {
	if e.closed {
		return
	}
	e.closed = true
	e.rescheduleLeaseTimerLocked(time.Time{})
	e.invalidateWatchesLocked()
}

func (e *Engine) persistLocked(mut Mutation) error {
	if e.persist == nil {
		return nil
	}
	prevSeq := e.logSeq
	e.logSeq++
	mut.LogSeq = e.logSeq
	err := e.persist(mut, e.SnapshotLocked)
	if err != nil {
		if errors.Is(err, objstore.ErrCommitUncertain) {
			e.invalidateWatchesLocked()
		} else {
			e.logSeq = prevSeq
		}
	}
	return err
}

func (e *Engine) canReadFastLocked(now time.Time) bool {
	if e.closed || e.expiryErr != nil {
		return false
	}
	return len(e.objectLeases) == 0 || (!e.earliestLeaseExpiry.IsZero() && now.Before(e.earliestLeaseExpiry))
}

func (e *Engine) ensureReadyLocked(now time.Time) error {
	if e.closed {
		return os.ErrClosed
	}
	return e.expireDueLeasesLocked(now)
}

func (e *Engine) expireDueLeasesLocked(now time.Time) error {
	if e.closed {
		return os.ErrClosed
	}
	if e.expiryErr != nil && now.Before(e.expiryRetryAt) {
		return e.expiryErr
	}
	if len(e.leaseHeap) == 0 || (!e.earliestLeaseExpiry.IsZero() && now.Before(e.earliestLeaseExpiry)) {
		return nil
	}
	var expired []*objectLease
	for _, lease := range e.leaseHeap {
		if !now.Before(lease.expiresAt) {
			expired = append(expired, lease)
		}
	}
	if len(expired) == 0 {
		return nil
	}
	sort.Slice(expired, func(i, j int) bool { return expired[i].id < expired[j].id })
	e.expiryErr = nil
	e.expiryRetryAt = time.Time{}
	defer func() { e.rescheduleLeaseTimerLocked(time.Now()) }()
	for _, lease := range expired {
		if err := e.deleteLeaseLocked(lease, now.UTC()); err != nil {
			e.invalidateWatchesLocked()
			if !errors.Is(err, objstore.ErrCommitUncertain) {
				e.expiryErr = err
				e.expiryBackoff = min(max(2*e.expiryBackoff, 50*time.Millisecond), time.Second)
				e.expiryRetryAt = time.Now().Add(e.expiryBackoff)
			}
			return err
		}
	}
	e.expiryBackoff = 0
	return nil
}
