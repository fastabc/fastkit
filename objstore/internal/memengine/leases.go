package memengine

import (
	"container/heap"
	"context"
	"errors"
	"math"
	"os"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

type leaseExpiryHeap []*objectLease

func (h leaseExpiryHeap) Len() int { return len(h) }
func (h leaseExpiryHeap) Less(i, j int) bool {
	if !h[i].expiresAt.Equal(h[j].expiresAt) {
		return h[i].expiresAt.Before(h[j].expiresAt)
	}
	return h[i].id < h[j].id
}
func (h leaseExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}
func (h *leaseExpiryHeap) Push(x any) {
	l := x.(*objectLease)
	l.heapIdx = len(*h)
	*h = append(*h, l)
}
func (h *leaseExpiryHeap) Pop() any {
	old := *h
	n := len(old)
	l := old[n-1]
	old[n-1] = nil
	l.heapIdx = -1
	*h = old[:n-1]
	return l
}

// GetLease implements objstore.LeaseStore.
func (e *Engine) GetLease(ctx context.Context, name string) (objstore.Lease, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Lease{}, err
	}
	if name == "" {
		return objstore.Lease{}, objstore.ErrInvalidLeaseRequest
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return objstore.Lease{}, os.ErrClosed
	}
	lease, ok := e.leases[name]
	if !ok {
		return objstore.Lease{}, objstore.ErrNotFound
	}
	return lease, nil
}

// AcquireLease implements objstore.LeaseStore.
func (e *Engine) AcquireLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Lease{}, false, err
	}
	if err := req.Validate(); err != nil {
		return objstore.Lease{}, false, err
	}
	unlock := e.lockForWrite()
	defer unlock()
	if e.closed {
		return objstore.Lease{}, false, os.ErrClosed
	}

	now := req.EffectiveTime()
	prev, exists := e.leases[req.Name]
	if exists && prev.Holder != req.Holder && prev.ExpiresAt.After(now) {
		return prev, false, nil
	}
	prevVersion := e.version
	e.version++
	next := objstore.Lease{
		Name:      req.Name,
		Holder:    req.Holder,
		Metadata:  req.Metadata,
		Token:     e.version,
		ExpiresAt: now.Add(req.TTL),
		UpdatedAt: now,
	}
	e.leases[req.Name] = next
	leaseCopy := next
	if err := e.persistLocked(Mutation{Version: e.version, PutLease: &leaseCopy}); err != nil {
		if !errors.Is(err, objstore.ErrCommitUncertain) {
			e.version = prevVersion
			if exists {
				e.leases[req.Name] = prev
			} else {
				delete(e.leases, req.Name)
			}
		}
		return objstore.Lease{}, false, err
	}
	return next, true, nil
}

// RenewLease implements objstore.LeaseStore.
func (e *Engine) RenewLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Lease{}, false, err
	}
	if err := req.Validate(); err != nil {
		return objstore.Lease{}, false, err
	}
	unlock := e.lockForWrite()
	defer unlock()
	if e.closed {
		return objstore.Lease{}, false, os.ErrClosed
	}

	prev, ok := e.leases[req.Name]
	if !ok {
		return objstore.Lease{}, false, objstore.ErrNotFound
	}
	now := req.EffectiveTime()
	if prev.Holder != req.Holder || prev.Token != req.Token || !prev.ExpiresAt.After(now) {
		return prev, false, nil
	}
	next := prev
	next.ExpiresAt = now.Add(req.TTL)
	next.UpdatedAt = now
	next.Metadata = req.Metadata
	e.leases[req.Name] = next
	leaseCopy := next
	if err := e.persistLocked(Mutation{Version: e.version, PutLease: &leaseCopy}); err != nil {
		if !errors.Is(err, objstore.ErrCommitUncertain) {
			e.leases[req.Name] = prev
		}
		return objstore.Lease{}, false, err
	}
	return next, true, nil
}

// ReleaseLease implements objstore.LeaseStore.
func (e *Engine) ReleaseLease(ctx context.Context, req objstore.LeaseRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := req.ValidateIdentity(); err != nil {
		return err
	}
	unlock := e.lockForWrite()
	defer unlock()
	if e.closed {
		return os.ErrClosed
	}

	prev, ok := e.leases[req.Name]
	if !ok {
		return objstore.ErrNotFound
	}
	if prev.Holder != req.Holder || prev.Token != req.Token {
		return objstore.ErrConflict
	}
	prevVersion := e.version
	delete(e.leases, req.Name)
	e.version++
	if err := e.persistLocked(Mutation{Version: e.version, DeleteLease: req.Name}); err != nil {
		if !errors.Is(err, objstore.ErrCommitUncertain) {
			e.leases[req.Name] = prev
			e.version = prevVersion
		}
		return err
	}
	return nil
}

// GrantLease implements objstore.Store.
func (e *Engine) GrantLease(ctx context.Context, ttl time.Duration) (objstore.LeaseID, error) {
	return e.grantLease(ctx, ttl, nil)
}

func (e *Engine) grantLease(ctx context.Context, ttl time.Duration, token *objstore.FenceToken) (objstore.LeaseID, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if ttl <= 0 {
		return 0, objstore.ErrInvalidLeaseTTL
	}
	unlock := e.lockForWrite()
	defer unlock()
	now := time.Now()
	if token != nil {
		if err := e.checkFenceLocked(*token, now); err != nil {
			return 0, err
		}
	}
	if err := e.ensureReadyLocked(now); err != nil {
		return 0, err
	}
	// Persistent stores reserve a block in the WAL before exposing any ID.
	// On recovery Load skips the entire previous reservation, even when the
	// store contained no bound objects. Legacy live IDs stay valid; new file
	// IDs start above the old sequential namespace used by normal deployments.
	if e.persist != nil && e.nextLeaseID >= e.leaseReservedThrough {
		const firstEpoch int64 = 1 << 48
		const block int64 = 1024
		base := max(e.nextLeaseID, firstEpoch)
		if base == math.MaxInt64 {
			return 0, errors.New("objstore: lease ID exhausted")
		}
		end := base + min(block, math.MaxInt64-base)
		if err := e.persistLocked(Mutation{Version: e.version, LeaseReservedThrough: end}); err != nil {
			// An uncertain write never grants an ID. A later successful reservation
			// must first make a range durable before it can hand out IDs.
			return 0, err
		}
		e.nextLeaseID, e.leaseReservedThrough = base, end
	}
	if e.nextLeaseID == math.MaxInt64 {
		return 0, errors.New("objstore: lease ID exhausted")
	}
	e.nextLeaseID++
	id := objstore.LeaseID(e.nextLeaseID)
	lease := &objectLease{
		id:        id,
		ttl:       ttl,
		expiresAt: now.Add(ttl),
		keys:      make(map[objstore.Key]struct{}),
		heapIdx:   -1,
	}
	e.objectLeases[id] = lease
	heap.Push(&e.leaseHeap, lease)
	e.rescheduleLeaseTimerLocked(now)
	return id, nil
}

// KeepAlive implements objstore.Store.
func (e *Engine) KeepAlive(ctx context.Context, id objstore.LeaseID) error {
	return e.keepAlive(ctx, id, nil)
}

func (e *Engine) keepAlive(ctx context.Context, id objstore.LeaseID, token *objstore.FenceToken) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 {
		return objstore.ErrLeaseNotFound
	}
	// A KeepAlive on a live object lease changes only its in-memory expiry.
	// It need not wait for the file backend's WAL commit lock across disk I/O.
	// Staged durable changes publish under this same mutex; a pending revoke
	// or ownership change may linearize after the renewal. If expiration
	// cleanup is due (or failed), take the normal serialized path because
	// that cleanup can modify durable objects and their revision history.
	e.mu.Lock()
	now := time.Now()
	if e.canReadFastLocked(now) {
		defer e.mu.Unlock()
		return e.renewObjectLeaseLocked(ctx, id, token, now)
	}
	e.mu.Unlock()
	unlock := e.lockForWrite()
	defer unlock()
	return e.renewObjectLeaseLocked(ctx, id, token, time.Now())
}

func (e *Engine) renewObjectLeaseLocked(ctx context.Context, id objstore.LeaseID, token *objstore.FenceToken, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if token != nil {
		if err := e.checkFenceLocked(*token, now); err != nil {
			return err
		}
	}
	lease, err := e.activeLeaseLocked(id, now)
	if err != nil {
		return err
	}
	lease.expiresAt = now.Add(lease.ttl)
	if lease.heapIdx >= 0 {
		heap.Fix(&e.leaseHeap, lease.heapIdx)
	}
	e.rescheduleLeaseTimerLocked(now)
	return nil
}

// RevokeLease implements objstore.Store.
func (e *Engine) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	return e.revokeLease(ctx, id, nil)
}

func (e *Engine) revokeLease(ctx context.Context, id objstore.LeaseID, token *objstore.FenceToken) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 {
		return objstore.ErrLeaseNotFound
	}
	unlock := e.lockForWrite()
	defer unlock()
	now := time.Now()
	if token != nil {
		if err := e.checkFenceLocked(*token, now); err != nil {
			return err
		}
	}
	lease, err := e.activeLeaseLocked(id, now)
	if err != nil {
		return err
	}
	err = e.deleteLeaseLocked(lease, now.UTC())
	e.rescheduleLeaseTimerLocked(now)
	return err
}

// PutWithLease implements objstore.Store.
func (e *Engine) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	return e.putObject(obj, false, lease, nil)
}

// CreateWithLease implements objstore.Store.
func (e *Engine) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	return e.putObject(obj, true, lease, nil)
}

func (e *Engine) activeLeaseLocked(id objstore.LeaseID, now time.Time) (*objectLease, error) {
	if e.closed {
		return nil, os.ErrClosed
	}
	lease := e.objectLeases[id]
	if lease == nil || !now.Before(lease.expiresAt) {
		return nil, objstore.ErrLeaseNotFound
	}
	if err := e.expireDueLeasesLocked(now); err != nil {
		return nil, err
	}
	return lease, nil
}

func (e *Engine) rebindObjectLeaseLocked(key objstore.Key, oldLease objstore.LeaseID, newLease *objectLease) {
	if oldLease != 0 && (newLease == nil || newLease.id != oldLease) {
		e.detachKeyFromLeaseLocked(key, oldLease)
	}
	if newLease != nil {
		newLease.keys[key] = struct{}{}
	}
}

func (e *Engine) detachKeyFromLeaseLocked(key objstore.Key, leaseID objstore.LeaseID) {
	if leaseID == 0 {
		return
	}
	if lease, ok := e.objectLeases[leaseID]; ok {
		delete(lease.keys, key)
	}
}

func (e *Engine) removeObjectLeaseLocked(lease *objectLease) {
	delete(e.objectLeases, lease.id)
	if lease.heapIdx >= 0 && lease.heapIdx < len(e.leaseHeap) && e.leaseHeap[lease.heapIdx] == lease {
		heap.Remove(&e.leaseHeap, lease.heapIdx)
	}
}

func (e *Engine) deleteLeaseLocked(lease *objectLease, now time.Time) error {
	var removed []objstore.Object
	for key := range lease.keys {
		if current, ok := e.objects[key]; ok && current.Lease == lease.id {
			removed = append(removed, current)
		}
	}
	prevPersistedTTL, hadPersisted := e.persistedLeases[lease.id]
	if len(removed) == 0 && !hadPersisted {
		e.removeObjectLeaseLocked(lease)
		return nil
	}
	prevVersion := e.version
	mut := Mutation{}
	if hadPersisted {
		delete(e.persistedLeases, lease.id)
		mut.DeleteObjectLease = lease.id
	}
	if len(removed) > 0 {
		objstore.SortObjects(removed)
		mut.DeleteObjects = make([]objstore.Key, 0, len(removed))
		for _, prev := range removed {
			e.deleteIndexLocked(prev.Key)
			mut.DeleteObjects = append(mut.DeleteObjects, prev.Key)
		}
		e.version++
	}
	mut.Version = e.version
	if err := e.persistLocked(mut); err != nil {
		if errors.Is(err, objstore.ErrCommitUncertain) {
			e.removeObjectLeaseLocked(lease)
		} else {
			e.version = prevVersion
			for _, prev := range removed {
				e.putIndexLocked(prev)
			}
			if hadPersisted {
				e.persistedLeases[lease.id] = prevPersistedTTL
			}
		}
		return err
	}
	e.removeObjectLeaseLocked(lease)
	if len(removed) == 0 {
		return nil
	}
	batch := objstore.RevisionBatch{Revision: e.version, Events: make([]objstore.Event, 0, len(removed))}
	for _, prev := range removed {
		ev := objstore.Event{
			Type:   objstore.EventDelete,
			Object: objstore.Object{Key: prev.Key, Revision: e.version, UpdatedAt: now},
		}
		batch.Events = append(batch.Events, ev)
	}
	e.broadcastRevisionLocked(batch)
	return nil
}

func (e *Engine) onLeaseTimer() {
	now := time.Now()
	e.mu.RLock()
	if e.closed ||
		(e.expiryErr != nil && now.Before(e.expiryRetryAt)) ||
		(e.expiryErr == nil && (len(e.objectLeases) == 0 || (!e.earliestLeaseExpiry.IsZero() && now.Before(e.earliestLeaseExpiry)))) {
		e.mu.RUnlock()
		return
	}
	e.mu.RUnlock()

	unlock := e.lockForWrite()
	if e.closed {
		unlock()
		return
	}
	now = time.Now()
	if e.expiryErr != nil && now.Before(e.expiryRetryAt) {
		unlock()
		return
	}
	if e.expiryErr == nil && (len(e.objectLeases) == 0 || (!e.earliestLeaseExpiry.IsZero() && now.Before(e.earliestLeaseExpiry))) {
		unlock()
		return
	}
	e.earliestLeaseExpiry = time.Time{}
	retrying := e.expiryErr != nil
	err := e.expireDueLeasesLocked(now)
	if err == nil {
		e.rescheduleLeaseTimerLocked(time.Now())
	}
	warn := e.warn
	unlock()
	if err != nil && warn != nil && (!retrying || errors.Is(err, objstore.ErrCommitUncertain)) {
		warn("lease expiry interrupted watch continuity", err)
	}
}

func (e *Engine) rescheduleLeaseTimerLocked(now time.Time) {
	if e.closed || len(e.leaseHeap) == 0 {
		if e.leaseTimer != nil {
			e.leaseTimer.Stop()
			e.leaseTimer = nil
		}
		e.earliestLeaseExpiry = time.Time{}
		return
	}
	earliest := e.leaseHeap[0].expiresAt
	if e.leaseTimer != nil && earliest.Equal(e.earliestLeaseExpiry) && e.expiryErr == nil {
		return
	}
	e.earliestLeaseExpiry = earliest
	delay := max(earliest.Sub(now), e.expiryRetryAt.Sub(now), time.Millisecond)
	if e.leaseTimer != nil {
		e.leaseTimer.Reset(delay)
	} else {
		e.leaseTimer = time.AfterFunc(delay, e.onLeaseTimer)
	}
}
