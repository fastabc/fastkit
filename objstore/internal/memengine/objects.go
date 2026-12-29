package memengine

import (
	"context"
	"errors"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// Get implements objstore.Store.
func (e *Engine) Get(ctx context.Context, key objstore.Key) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if err := key.Validate(); err != nil {
		return objstore.Object{}, err
	}
	norm := key.Normalized()
	now := time.Now()
	e.mu.RLock()
	if e.canReadFastLocked(now) {
		obj, ok := e.objects[norm]
		e.mu.RUnlock()
		if !ok {
			return objstore.Object{}, objstore.ErrNotFound
		}
		return obj.Clone(), nil
	}
	e.mu.RUnlock()

	unlock := e.lockForWrite()
	defer unlock()
	if err := e.ensureReadyLocked(time.Now()); err != nil {
		return objstore.Object{}, err
	}
	obj, ok := e.objects[norm]
	if !ok {
		return objstore.Object{}, objstore.ErrNotFound
	}
	return obj.Clone(), nil
}

// List implements objstore.Store.
func (e *Engine) List(ctx context.Context, r objstore.Range) ([]objstore.Object, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	e.mu.RLock()
	if e.canReadFastLocked(now) {
		out := e.scanRangeLocked(r)
		e.mu.RUnlock()
		return out, nil
	}
	e.mu.RUnlock()

	unlock := e.lockForWrite()
	defer unlock()
	if err := e.ensureReadyLocked(time.Now()); err != nil {
		return nil, err
	}
	return e.scanRangeLocked(r), nil
}

// ListMeta implements objstore.MetaLister without copying Object.Data.
func (e *Engine) ListMeta(ctx context.Context, r objstore.Range) ([]objstore.ObjectMeta, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	e.mu.RLock()
	if e.canReadFastLocked(now) {
		out := e.scanMetaLocked(r)
		e.mu.RUnlock()
		return out, nil
	}
	e.mu.RUnlock()

	unlock := e.lockForWrite()
	defer unlock()
	if err := e.ensureReadyLocked(time.Now()); err != nil {
		return nil, err
	}
	return e.scanMetaLocked(r), nil
}

// Put implements objstore.Store.
func (e *Engine) Put(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	return e.putObject(obj, false, 0, nil)
}

// Create implements objstore.Store.
func (e *Engine) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	return e.putObject(obj, true, 0, nil)
}

func (e *Engine) putObject(obj objstore.Object, createOnly bool, leaseID objstore.LeaseID, token *objstore.FenceToken) (objstore.Object, error) {
	if err := obj.Key.Validate(); err != nil {
		return objstore.Object{}, err
	}
	unlock := e.lockForWrite()
	defer unlock()

	now := time.Now()
	if token != nil {
		if err := e.checkFenceLocked(*token, now); err != nil {
			return objstore.Object{}, err
		}
	}
	var lease *objectLease
	if leaseID != 0 {
		if leaseID < 0 {
			return objstore.Object{}, objstore.ErrLeaseNotFound
		}
		var err error
		lease, err = e.activeLeaseLocked(leaseID, now)
		if err != nil {
			return objstore.Object{}, err
		}
	} else if err := e.ensureReadyLocked(now); err != nil {
		return objstore.Object{}, err
	}

	obj.Key = obj.Key.Normalized()
	if obj.Revision < 0 {
		return objstore.Object{}, objstore.ErrConflict
	}
	prev, exists := e.objects[obj.Key]
	if createOnly && (exists || obj.Revision != 0) {
		return objstore.Object{}, objstore.ErrConflict
	}
	if obj.Revision != 0 && (!exists || prev.Revision != obj.Revision) {
		return objstore.Object{}, objstore.ErrConflict
	}

	prevVersion := e.version
	var prevPersistedTTL time.Duration
	hadPersisted := false
	var newPersistedLease *StoredObjectLease
	if lease != nil {
		prevPersistedTTL, hadPersisted = e.persistedLeases[lease.id]
		if !hadPersisted {
			e.persistedLeases[lease.id] = lease.ttl
			newPersistedLease = &StoredObjectLease{ID: lease.id, TTL: lease.ttl}
		}
	}

	e.version++
	obj.Revision = e.version
	obj.UpdatedAt = now.UTC()
	obj.Lease = leaseID
	stored := obj.Clone()
	e.putIndexLocked(stored)

	mut := Mutation{
		Version:        e.version,
		PutObjects:     []objstore.Object{stored},
		PutObjectLease: newPersistedLease,
	}
	if err := e.persistLocked(mut); err != nil {
		if errors.Is(err, objstore.ErrCommitUncertain) {
			e.rebindObjectLeaseLocked(obj.Key, prev.Lease, lease)
		} else {
			e.version = prevVersion
			if exists {
				e.putIndexLocked(prev)
			} else {
				e.deleteIndexLocked(obj.Key)
			}
			if lease != nil {
				if hadPersisted {
					e.persistedLeases[lease.id] = prevPersistedTTL
				} else {
					delete(e.persistedLeases, lease.id)
				}
			}
		}
		return objstore.Object{}, err
	}
	e.rebindObjectLeaseLocked(obj.Key, prev.Lease, lease)
	e.broadcastObjectEventLocked(objstore.Event{Type: objstore.EventPut, Object: obj})
	return obj.Clone(), nil
}

// Delete implements objstore.Store.
func (e *Engine) Delete(ctx context.Context, key objstore.Key) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return e.deleteObject(key, 0, nil)
}

// DeleteIfRevision implements objstore.Store.
func (e *Engine) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rev <= 0 {
		return objstore.ErrConflict
	}
	return e.deleteObject(key, rev, nil)
}

func (e *Engine) deleteObject(key objstore.Key, rev int64, token *objstore.FenceToken) error {
	if err := key.Validate(); err != nil {
		return err
	}
	unlock := e.lockForWrite()
	defer unlock()

	now := time.Now()
	if token != nil {
		if err := e.checkFenceLocked(*token, now); err != nil {
			return err
		}
	}
	if err := e.ensureReadyLocked(now); err != nil {
		return err
	}
	key = key.Normalized()
	prev, ok := e.objects[key]
	if !ok {
		return objstore.ErrNotFound
	}
	if rev != 0 && prev.Revision != rev {
		return objstore.ErrConflict
	}
	prevVersion := e.version
	e.version++
	deleted := objstore.Object{Key: key, Revision: e.version, UpdatedAt: now.UTC()}
	e.deleteIndexLocked(key)

	mut := Mutation{Version: e.version, DeleteObjects: []objstore.Key{key}}
	if err := e.persistLocked(mut); err != nil {
		if errors.Is(err, objstore.ErrCommitUncertain) {
			e.detachKeyFromLeaseLocked(key, prev.Lease)
		} else {
			e.version = prevVersion
			e.putIndexLocked(prev)
		}
		return err
	}
	e.detachKeyFromLeaseLocked(key, prev.Lease)
	e.broadcastObjectEventLocked(objstore.Event{Type: objstore.EventDelete, Object: deleted})
	return nil
}

// DeleteBatch implements objstore.Store.
func (e *Engine) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return e.deleteBatch(keys, nil)
}

func (e *Engine) deleteBatch(keys []objstore.Key, token *objstore.FenceToken) (int, error) {
	for _, raw := range keys {
		if err := raw.Validate(); err != nil {
			return 0, err
		}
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
	if len(keys) == 0 {
		return 0, nil
	}
	var removed []objstore.Object
	var delKeys []objstore.Key
	for _, raw := range keys {
		key := raw.Normalized()
		if prev, ok := e.objects[key]; ok {
			removed = append(removed, prev)
			delKeys = append(delKeys, key)
			e.deleteIndexLocked(key)
		}
	}
	if len(removed) == 0 {
		return 0, nil
	}
	prevVersion := e.version
	e.version++
	mut := Mutation{Version: e.version, DeleteObjects: delKeys}
	if err := e.persistLocked(mut); err != nil {
		if errors.Is(err, objstore.ErrCommitUncertain) {
			for _, prev := range removed {
				e.detachKeyFromLeaseLocked(prev.Key, prev.Lease)
			}
		} else {
			e.version = prevVersion
			for _, prev := range removed {
				e.putIndexLocked(prev)
			}
		}
		return 0, err
	}
	utcNow := now.UTC()
	batch := objstore.RevisionBatch{Revision: e.version, Events: make([]objstore.Event, 0, len(removed))}
	for _, prev := range removed {
		e.detachKeyFromLeaseLocked(prev.Key, prev.Lease)
		ev := objstore.Event{
			Type:   objstore.EventDelete,
			Object: objstore.Object{Key: prev.Key, Revision: e.version, UpdatedAt: utcNow},
		}
		batch.Events = append(batch.Events, ev)
	}
	e.broadcastRevisionLocked(batch)
	return len(removed), nil
}

// Apply implements objstore.Store.
func (e *Engine) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	return e.applyChanges(ctx, changes, nil)
}

func (e *Engine) applyChanges(ctx context.Context, changes []objstore.Change, token *objstore.FenceToken) (int64, error) {
	if err := objstore.ValidateChanges(changes); err != nil {
		return 0, err
	}
	unlock := e.lockForWrite()
	defer unlock()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	now := time.Now()
	if err := e.ensureReadyLocked(now); err != nil {
		return 0, err
	}
	if token != nil {
		if err := e.checkFenceLocked(*token, now); err != nil {
			return 0, err
		}
	}
	if len(changes) == 0 {
		return e.version, nil
	}
	type leasedChange struct {
		change objstore.Change
		lease  *objectLease
	}
	mutations := make([]leasedChange, 0, len(changes))
	for _, ch := range changes {
		key := ch.Object.Key.Normalized()
		current, exists := e.objects[key]
		mutate, err := needsMutation(ch, current.Revision, exists)
		if err != nil {
			return 0, err
		}
		if !mutate {
			continue
		}
		mutations = append(mutations, leasedChange{change: ch})
	}
	if len(mutations) == 0 {
		return e.version, nil
	}
	for i := range mutations {
		if id := mutations[i].change.Object.Lease; id != 0 {
			lease, err := e.activeLeaseLocked(id, now)
			if err != nil {
				return 0, err
			}
			mutations[i].lease = lease
		}
	}

	utcNow := now.UTC()
	prevVersion := e.version
	batch := objstore.RevisionBatch{Revision: prevVersion + 1, Events: make([]objstore.Event, 0, len(mutations))}
	mut := Mutation{Version: batch.Revision}
	type rollbackEntry struct {
		key     objstore.Key
		prev    objstore.Object
		existed bool
		lease   *objectLease
	}
	rollback := make([]rollbackEntry, 0, len(mutations))
	for _, pending := range mutations {
		ch, lease := pending.change, pending.lease
		obj := ch.Object.Clone()
		obj.Key = obj.Key.Normalized()
		obj.Revision, obj.UpdatedAt = batch.Revision, utcNow
		prev, existed := e.objects[obj.Key]
		rollback = append(rollback, rollbackEntry{key: obj.Key, prev: prev, existed: existed, lease: lease})
		if lease != nil {
			if _, exists := e.persistedLeases[lease.id]; !exists {
				e.persistedLeases[lease.id] = lease.ttl
				mut.PutObjectLeases = append(mut.PutObjectLeases, StoredObjectLease{ID: lease.id, TTL: lease.ttl})
			}
		}
		eventType := objstore.EventDelete
		if ch.Delete {
			e.deleteIndexLocked(obj.Key)
			mut.DeleteObjects = append(mut.DeleteObjects, obj.Key)
		} else {
			e.putIndexLocked(obj)
			mut.PutObjects = append(mut.PutObjects, obj)
			eventType = objstore.EventPut
		}
		batch.Events = append(batch.Events, objstore.Event{Type: eventType, Object: obj})
	}
	e.version = batch.Revision

	if err := e.persistLocked(mut); err != nil {
		if errors.Is(err, objstore.ErrCommitUncertain) {
			for _, entry := range rollback {
				e.rebindObjectLeaseLocked(entry.key, entry.prev.Lease, entry.lease)
			}
		} else {
			e.version = prevVersion
			for _, lease := range mut.PutObjectLeases {
				delete(e.persistedLeases, lease.ID)
			}
			for i := len(rollback) - 1; i >= 0; i-- {
				entry := rollback[i]
				if entry.existed {
					e.putIndexLocked(entry.prev)
				} else {
					e.deleteIndexLocked(entry.key)
				}
			}
		}
		return 0, err
	}
	for _, entry := range rollback {
		e.rebindObjectLeaseLocked(entry.key, entry.prev.Lease, entry.lease)
	}
	e.broadcastRevisionLocked(batch)
	return batch.Revision, nil
}

// Check the entire read set before looking up target leases in either view.
func needsMutation(ch objstore.Change, rev int64, exists bool) (bool, error) {
	if !ch.Unconditional && ch.Object.Revision != rev {
		return false, objstore.ErrConflict
	}
	return !ch.CheckOnly && (!ch.Delete || exists), nil
}
