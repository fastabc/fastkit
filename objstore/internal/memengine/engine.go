// Package memengine provides the shared in-memory object, lease, object-lease,
// transaction, view, metadata, and revision-watch engine backing objstore/memory
// and objstore/file.
package memengine

import (
	"context"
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
	defaultWatchHistory      = 1024
)

// StoredObjectLease is the JSON-persisted metadata for an object lease.
type StoredObjectLease struct {
	ID  objstore.LeaseID `json:"id"`
	TTL time.Duration    `json:"ttl"`
}

// Snapshot is the full serialized state handed to Persist on checkpoint/compaction.
type Snapshot struct {
	Version      int64               `json:"version"`
	LogSeq       int64               `json:"logSeq,omitempty"`
	Objects      []objstore.Object   `json:"objects,omitempty"`
	Leases       []objstore.Lease    `json:"leases,omitempty"`
	ObjectLeases []StoredObjectLease `json:"objectLeases,omitempty"`
}

// Mutation captures one atomic state delta for O(mutation) WAL persistence.
type Mutation struct {
	Version           int64              `json:"v"`
	LogSeq            int64              `json:"seq,omitempty"`
	PutObjects        []objstore.Object  `json:"put,omitempty"`
	DeleteObjects     []objstore.Key     `json:"del,omitempty"`
	PutLease          *objstore.Lease    `json:"pl,omitempty"`
	DeleteLease       string             `json:"dl,omitempty"`
	PutObjectLease    *StoredObjectLease `json:"pol,omitempty"`
	DeleteObjectLease objstore.LeaseID   `json:"dol,omitempty"`
}

// ApplyMutations folds committed WAL mutations onto base Snapshot in order.
func ApplyMutations(base Snapshot, mutations []Mutation) Snapshot {
	if len(mutations) == 0 {
		return base
	}
	objs := make(map[objstore.Key]objstore.Object, len(base.Objects))
	for _, o := range base.Objects {
		objs[o.Key.Normalized()] = o
	}
	leases := make(map[string]objstore.Lease, len(base.Leases))
	for _, l := range base.Leases {
		leases[l.Name] = l
	}
	objLeases := make(map[objstore.LeaseID]time.Duration, len(base.ObjectLeases))
	for _, ol := range base.ObjectLeases {
		objLeases[ol.ID] = ol.TTL
	}
	ver := base.Version
	logSeq := base.LogSeq
	for _, m := range mutations {
		if m.LogSeq > 0 && m.LogSeq <= base.LogSeq {
			continue
		}
		if m.LogSeq == 0 && m.Version <= base.Version {
			continue
		}
		if m.LogSeq > logSeq {
			logSeq = m.LogSeq
		}
		if m.Version > ver {
			ver = m.Version
		}
		for _, o := range m.PutObjects {
			o.Key = o.Key.Normalized()
			objs[o.Key] = o
		}
		for _, k := range m.DeleteObjects {
			delete(objs, k.Normalized())
		}
		if m.PutLease != nil {
			leases[m.PutLease.Name] = *m.PutLease
		}
		if m.DeleteLease != "" {
			delete(leases, m.DeleteLease)
		}
		if m.PutObjectLease != nil {
			objLeases[m.PutObjectLease.ID] = m.PutObjectLease.TTL
		}
		if m.DeleteObjectLease != 0 {
			delete(objLeases, m.DeleteObjectLease)
		}
	}
	out := Snapshot{Version: ver, LogSeq: logSeq}
	if len(objs) > 0 {
		out.Objects = make([]objstore.Object, 0, len(objs))
		for _, o := range objs {
			out.Objects = append(out.Objects, o)
		}
		objstore.SortObjects(out.Objects)
	}
	if len(leases) > 0 {
		out.Leases = make([]objstore.Lease, 0, len(leases))
		for _, l := range leases {
			out.Leases = append(out.Leases, l)
		}
		sort.Slice(out.Leases, func(i, j int) bool { return out.Leases[i].Name < out.Leases[j].Name })
	}
	if len(objLeases) > 0 {
		out.ObjectLeases = make([]StoredObjectLease, 0, len(objLeases))
		for id, ttl := range objLeases {
			out.ObjectLeases = append(out.ObjectLeases, StoredObjectLease{ID: id, TTL: ttl})
		}
		slices.SortFunc(out.ObjectLeases, func(a, b StoredObjectLease) int {
			if a.ID < b.ID {
				return -1
			}
			if a.ID > b.ID {
				return 1
			}
			return 0
		})
	}
	return out
}

// Options configures an Engine.
type Options struct {
	// Persist, when non-nil, runs while holding Engine's write lock before a
	// mutation becomes visible. snapshot lazily builds a full Snapshot only
	// when compacting. Returning nil or an error wrapping ErrCommitUncertain
	// keeps memory state (closing watches on ErrCommitUncertain). Any other
	// error rolls memory back.
	Persist func(Mutation, func() Snapshot) error
	// Warn optionally logs asynchronous lease-expiry interruptions.
	Warn func(msg string, err error)
	// WatchBuffer sets per-watcher channel capacity (default 2048).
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
	mu                  sync.RWMutex
	closed              bool
	version             int64
	logSeq              int64
	objects             map[objstore.Key]objstore.Object
	byKind              map[string]map[objstore.Key]objstore.Object
	byScopeKind         map[scopeKindKey]map[objstore.Key]objstore.Object
	leases              map[string]objstore.Lease
	objectLeases        map[objstore.LeaseID]*objectLease
	persistedLeases     map[objstore.LeaseID]time.Duration
	nextLeaseID         int64
	nextWatcherID       uint64
	watchers            map[uint64]revisionWatcher
	historyFloor        int64
	history             []objstore.RevisionBatch
	droppedWatchEvents  int64
	earliestLeaseExpiry time.Time
	leaseTimer          *time.Timer
	expiryErr           error
	expiryRetryAt       time.Time
	expiryBackoff       time.Duration

	persist      func(Mutation, func() Snapshot) error
	warn         func(string, error)
	watchBuffer  int
	watchHistory int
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
		buf = 2048
	}
	hist := opts.WatchHistory
	if hist <= 0 {
		hist = defaultWatchHistory
	}
	return &Engine{
		objects:         make(map[objstore.Key]objstore.Object),
		byKind:          make(map[string]map[objstore.Key]objstore.Object),
		byScopeKind:     make(map[scopeKindKey]map[objstore.Key]objstore.Object),
		leases:          make(map[string]objstore.Lease),
		objectLeases:    make(map[objstore.LeaseID]*objectLease),
		persistedLeases: make(map[objstore.LeaseID]time.Duration),
		watchers:        make(map[uint64]revisionWatcher),
		persist:         opts.Persist,
		warn:            opts.Warn,
		watchBuffer:     buf,
		watchHistory:    hist,
	}
}

func (e *Engine) putIndexLocked(obj objstore.Object) {
	e.objects[obj.Key] = obj
	km := e.byKind[obj.Key.Kind]
	if km == nil {
		km = make(map[objstore.Key]objstore.Object)
		e.byKind[obj.Key.Kind] = km
	}
	km[obj.Key] = obj
	sk := scopeKindKey{scope: obj.Key.Scope, kind: obj.Key.Kind}
	skm := e.byScopeKind[sk]
	if skm == nil {
		skm = make(map[objstore.Key]objstore.Object)
		e.byScopeKind[sk] = skm
	}
	skm[obj.Key] = obj
}

func (e *Engine) deleteIndexLocked(key objstore.Key) {
	delete(e.objects, key)
	if km := e.byKind[key.Kind]; km != nil {
		delete(km, key)
		if len(km) == 0 {
			delete(e.byKind, key.Kind)
		}
	}
	sk := scopeKindKey{scope: key.Scope, kind: key.Kind}
	if skm := e.byScopeKind[sk]; skm != nil {
		delete(skm, key)
		if len(skm) == 0 {
			delete(e.byScopeKind, sk)
		}
	}
}

// Lock acquires the write mutex for coordinated store maintenance.
func (e *Engine) Lock() { e.mu.Lock() }

// Unlock releases the write mutex.
func (e *Engine) Unlock() { e.mu.Unlock() }

// SnapshotLocked returns a deterministic Snapshot while holding e.mu.
func (e *Engine) SnapshotLocked() Snapshot {
	snap := Snapshot{Version: e.version, LogSeq: e.logSeq}
	if len(e.objects) > 0 {
		snap.Objects = make([]objstore.Object, 0, len(e.objects))
		for _, obj := range e.objects {
			snap.Objects = append(snap.Objects, obj.Clone())
		}
		objstore.SortObjects(snap.Objects)
	}
	if len(e.leases) > 0 {
		snap.Leases = make([]objstore.Lease, 0, len(e.leases))
		for _, l := range e.leases {
			snap.Leases = append(snap.Leases, l)
		}
		sort.Slice(snap.Leases, func(i, j int) bool { return snap.Leases[i].Name < snap.Leases[j].Name })
	}
	if len(e.persistedLeases) > 0 {
		snap.ObjectLeases = make([]StoredObjectLease, 0, len(e.persistedLeases))
		for id, ttl := range e.persistedLeases {
			snap.ObjectLeases = append(snap.ObjectLeases, StoredObjectLease{ID: id, TTL: ttl})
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
	return snap
}

// Load populates the engine from a persisted Snapshot before serving traffic.
func (e *Engine) Load(snap Snapshot, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.version = snap.Version
	e.logSeq = max(snap.LogSeq, snap.Version)
	e.historyFloor = snap.Version
	e.history = nil
	e.objects = make(map[objstore.Key]objstore.Object, len(snap.Objects))
	e.byKind = make(map[string]map[objstore.Key]objstore.Object)
	e.byScopeKind = make(map[scopeKindKey]map[objstore.Key]objstore.Object)
	for _, obj := range snap.Objects {
		obj.Key = obj.Key.Normalized()
		e.putIndexLocked(obj.Clone())
	}
	e.leases = make(map[string]objstore.Lease, len(snap.Leases))
	for _, l := range snap.Leases {
		e.leases[l.Name] = l
	}
	e.persistedLeases = make(map[objstore.LeaseID]time.Duration, len(snap.ObjectLeases))
	e.objectLeases = make(map[objstore.LeaseID]*objectLease, len(snap.ObjectLeases))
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
		e.objectLeases[persisted.ID] = &objectLease{
			id:        persisted.ID,
			ttl:       ttl,
			expiresAt: now.Add(ttl),
			keys:      make(map[objstore.Key]struct{}),
		}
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
			}
			e.objectLeases[obj.Lease] = lease
		}
		lease.keys[obj.Key] = struct{}{}
	}
	e.rescheduleLeaseTimerLocked(now)
}

// Close stops timers, invalidates watches, and invokes release under write lock.
func (e *Engine) Close(release func(Snapshot) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	if e.leaseTimer != nil {
		e.leaseTimer.Stop()
		e.leaseTimer = nil
	}
	e.earliestLeaseExpiry = time.Time{}
	e.invalidateWatchesLocked()
	if release != nil {
		return release(e.SnapshotLocked())
	}
	return nil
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
	if len(e.objectLeases) == 0 || (!e.earliestLeaseExpiry.IsZero() && now.Before(e.earliestLeaseExpiry)) {
		return nil
	}
	var expired []*objectLease
	for _, lease := range e.objectLeases {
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

func (e *Engine) sourceMapLocked(r objstore.Range) map[objstore.Key]objstore.Object {
	switch {
	case r.Kind != "" && r.Scope != "":
		return e.byScopeKind[scopeKindKey{scope: r.Scope, kind: r.Kind}]
	case r.Kind != "":
		return e.byKind[r.Kind]
	default:
		return e.objects
	}
}

func (e *Engine) scanRangeLocked(r objstore.Range) []objstore.Object {
	src := e.sourceMapLocked(r)
	if len(src) == 0 {
		return []objstore.Object{}
	}
	out := make([]objstore.Object, 0, len(src))
	for _, obj := range src {
		if r.Matches(obj.Key) {
			out = append(out, obj.Clone())
		}
	}
	objstore.SortObjects(out)
	return out
}

func (e *Engine) scanMetaLocked(r objstore.Range) []objstore.ObjectMeta {
	src := e.sourceMapLocked(r)
	if len(src) == 0 {
		return []objstore.ObjectMeta{}
	}
	out := make([]objstore.ObjectMeta, 0, len(src))
	for _, obj := range src {
		if r.Matches(obj.Key) {
			out = append(out, obj.Meta())
		}
	}
	objstore.SortObjectMeta(out)
	return out
}

// View implements objstore.Store.
func (e *Engine) View(ctx context.Context, ranges []objstore.Range) (objstore.View, error) {
	if err := ctx.Err(); err != nil {
		return objstore.View{}, err
	}
	now := time.Now()
	e.mu.RLock()
	if e.canReadFastLocked(now) {
		view := objstore.View{Revision: e.version, Objects: make(map[objstore.Range][]objstore.Object, len(ranges))}
		for _, r := range ranges {
			view.Objects[r] = e.scanRangeLocked(r)
		}
		e.mu.RUnlock()
		return view, nil
	}
	e.mu.RUnlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.ensureReadyLocked(time.Now()); err != nil {
		return objstore.View{}, err
	}
	view := objstore.View{Revision: e.version, Objects: make(map[objstore.Range][]objstore.Object, len(ranges))}
	for _, r := range ranges {
		view.Objects[r] = e.scanRangeLocked(r)
	}
	return view, nil
}

// Watch implements objstore.Store.
func (e *Engine) Watch(ctx context.Context, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	ch := make(chan objstore.RevisionBatch, e.watchBuffer)
	if ctx.Err() != nil {
		close(ch)
		return ch, nil
	}
	e.mu.Lock()
	if e.persist != nil {
		if err := e.ensureReadyLocked(time.Now()); err != nil {
			e.mu.Unlock()
			close(ch)
			return ch, err
		}
	} else if e.closed {
		e.mu.Unlock()
		close(ch)
		return ch, os.ErrClosed
	}
	id := e.nextWatcherID
	e.nextWatcherID++
	w := revisionWatcher{
		ranges: slices.Clone(ranges),
		ch:     ch,
		done:   make(chan struct{}),
	}
	e.watchers[id] = w
	e.mu.Unlock()

	go func() {
		select {
		case <-ctx.Done():
			e.mu.Lock()
			e.closeWatchLocked(id)
			e.mu.Unlock()
		case <-w.done:
		}
	}()
	return ch, nil
}

// WatchFrom implements objstore.ResumeWatcher, replaying retained revisions
// strictly greater than afterRevision and streaming subsequent commits.
// If afterRevision precedes retained history, WatchFrom returns a closed
// channel with a nil error so callers resync via View.
func (e *Engine) WatchFrom(ctx context.Context, afterRevision int64, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	if afterRevision < 0 {
		return nil, objstore.ErrInvalidRevision
	}
	if ctx.Err() != nil {
		ch := make(chan objstore.RevisionBatch)
		close(ch)
		return ch, nil
	}
	e.mu.Lock()
	if e.persist != nil {
		if err := e.ensureReadyLocked(time.Now()); err != nil {
			e.mu.Unlock()
			ch := make(chan objstore.RevisionBatch)
			close(ch)
			return ch, err
		}
	} else if e.closed {
		e.mu.Unlock()
		ch := make(chan objstore.RevisionBatch)
		close(ch)
		return ch, os.ErrClosed
	}
	if afterRevision < e.historyFloor {
		e.mu.Unlock()
		ch := make(chan objstore.RevisionBatch)
		close(ch)
		return ch, nil
	}
	var replay []objstore.RevisionBatch
	for _, b := range e.history {
		if b.Revision <= afterRevision {
			continue
		}
		filtered := objstore.FilterRevision(b, ranges)
		if len(filtered.Events) > 0 {
			replay = append(replay, filtered)
		}
	}
	ch := make(chan objstore.RevisionBatch, max(e.watchBuffer, len(replay)))
	for _, b := range replay {
		ch <- b
	}
	id := e.nextWatcherID
	e.nextWatcherID++
	w := revisionWatcher{
		ranges:      slices.Clone(ranges),
		minRevision: max(afterRevision, e.version),
		ch:          ch,
		done:        make(chan struct{}),
	}
	e.watchers[id] = w
	e.mu.Unlock()

	go func() {
		select {
		case <-ctx.Done():
			e.mu.Lock()
			e.closeWatchLocked(id)
			e.mu.Unlock()
		case <-w.done:
		}
	}()
	return ch, nil
}

// DroppedWatchEvents returns how many watch batches were dropped due to slow consumers.
func (e *Engine) DroppedWatchEvents() int64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.droppedWatchEvents
}

func (e *Engine) broadcastObjectEventLocked(ev objstore.Event) {
	e.broadcastRevisionLocked(objstore.RevisionBatch{
		Revision: ev.Object.Revision,
		Events:   []objstore.Event{ev},
	})
}

func (e *Engine) broadcastRevisionLocked(batch objstore.RevisionBatch) {
	if len(batch.Events) > 0 && e.watchHistory > 0 {
		e.history = append(e.history, objstore.FilterRevision(batch, nil))
		if len(e.history) > e.watchHistory {
			drop := len(e.history) - e.watchHistory
			if lastDropped := e.history[drop-1].Revision; lastDropped > e.historyFloor {
				e.historyFloor = lastDropped
			}
			remain := copy(e.history, e.history[drop:])
			clear(e.history[remain:])
			e.history = e.history[:remain]
		}
	}
	for id, w := range e.watchers {
		if batch.Revision <= w.minRevision {
			continue
		}
		filtered := objstore.FilterRevision(batch, w.ranges)
		if len(filtered.Events) == 0 {
			continue
		}
		select {
		case w.ch <- filtered:
		default:
			e.droppedWatchEvents++
			e.closeWatchLocked(id)
		}
	}
}

func (e *Engine) closeWatchLocked(id uint64) {
	if w, ok := e.watchers[id]; ok {
		delete(e.watchers, id)
		close(w.ch)
		close(w.done)
	}
}

func (e *Engine) invalidateWatchesLocked() {
	if e.version > e.historyFloor {
		e.historyFloor = e.version
	}
	e.history = nil
	for id := range e.watchers {
		e.closeWatchLocked(id)
	}
}
