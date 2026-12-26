package memengine

import (
	"time"

	"github.com/fastabc/fastkit/objstore"
)

func stageOneOp(ov *batchOverlay, op *BatchOp, now time.Time) (BatchResult, Mutation, stagedCommit, bool) {
	switch op.Kind {
	case OpPut, OpCreate:
		return stagePut(ov, op, op.Kind == OpCreate, now)
	case OpDelete:
		return stageDelete(ov, op, now)
	case OpDeleteBatch:
		return stageDeleteBatch(ov, op, now)
	case OpApply:
		return stageApply(ov, op, now)
	case OpRevokeLease:
		return stageRevokeLease(ov, op, now)
	case OpAcquireLease:
		return stageAcquireLease(ov, op)
	case OpRenewLease:
		return stageRenewLease(ov, op)
	case OpReleaseLease:
		return stageReleaseLease(ov, op)
	default:
		return BatchResult{Err: objstore.ErrConflict}, Mutation{}, stagedCommit{}, false
	}
}

func stagePut(ov *batchOverlay, op *BatchOp, createOnly bool, now time.Time) (BatchResult, Mutation, stagedCommit, bool) {
	if err := op.Object.Key.Validate(); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	if err := ov.checkFence(op.Fence, now); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	var lease *objectLease
	if op.LeaseID != 0 {
		var err error
		lease, err = ov.activeObjectLease(op.LeaseID, now)
		if err != nil {
			return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
		}
	}
	obj := op.Object
	obj.Key = obj.Key.Normalized()
	if obj.Revision < 0 {
		return BatchResult{Err: objstore.ErrConflict}, Mutation{}, stagedCommit{}, false
	}
	prev, exists := ov.getObject(obj.Key)
	if createOnly && (exists || obj.Revision != 0) {
		return BatchResult{Err: objstore.ErrConflict}, Mutation{}, stagedCommit{}, false
	}
	if obj.Revision != 0 && (!exists || prev.Revision != obj.Revision) {
		return BatchResult{Err: objstore.ErrConflict}, Mutation{}, stagedCommit{}, false
	}

	var newPersistedLease *StoredObjectLease
	if lease != nil && !ov.hasPersistedLease(lease.id) {
		ov.setPersistedLease(lease.id, lease.ttl)
		newPersistedLease = &StoredObjectLease{ID: lease.id, TTL: lease.ttl}
	}

	ov.version++
	ov.logSeq++
	obj.Revision = ov.version
	obj.UpdatedAt = now.UTC()
	obj.Lease = op.LeaseID
	stored := obj.Clone()
	ov.setObject(stored)

	mut := Mutation{
		Version:        ov.version,
		LogSeq:         ov.logSeq,
		PutObjects:     []objstore.Object{stored},
		PutObjectLease: newPersistedLease,
	}
	commit := stagedCommit{
		version:        ov.version,
		logSeq:         ov.logSeq,
		putObjects:     []objstore.Object{stored},
		rebinds:        []leaseRebind{{key: obj.Key, oldLease: prev.Lease, newLease: lease}},
		putObjectLease: newPersistedLease,
		watchBatch: objstore.RevisionBatch{
			Revision: ov.version,
			Events:   []objstore.Event{{Type: objstore.EventPut, Object: obj.Clone()}},
		},
	}
	return BatchResult{Obj: obj.Clone(), HasMutation: true}, mut, commit, true
}

func stageDelete(ov *batchOverlay, op *BatchOp, now time.Time) (BatchResult, Mutation, stagedCommit, bool) {
	if err := op.Key.Validate(); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	if err := ov.checkFence(op.Fence, now); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	key := op.Key.Normalized()
	prev, ok := ov.getObject(key)
	if !ok {
		return BatchResult{Err: objstore.ErrNotFound}, Mutation{}, stagedCommit{}, false
	}
	if op.Revision != 0 && prev.Revision != op.Revision {
		return BatchResult{Err: objstore.ErrConflict}, Mutation{}, stagedCommit{}, false
	}
	ov.version++
	ov.logSeq++
	ov.deleteObject(key)
	deleted := objstore.Object{Key: key, Revision: ov.version, UpdatedAt: now.UTC()}
	mut := Mutation{Version: ov.version, LogSeq: ov.logSeq, DeleteObjects: []objstore.Key{key}}
	commit := stagedCommit{
		version:       ov.version,
		logSeq:        ov.logSeq,
		deleteObjects: []objstore.Key{key},
		rebinds:       []leaseRebind{{key: key, oldLease: prev.Lease, detachAll: true}},
		watchBatch: objstore.RevisionBatch{
			Revision: ov.version,
			Events:   []objstore.Event{{Type: objstore.EventDelete, Object: deleted}},
		},
	}
	return BatchResult{HasMutation: true}, mut, commit, true
}

func stageDeleteBatch(ov *batchOverlay, op *BatchOp, now time.Time) (BatchResult, Mutation, stagedCommit, bool) {
	for _, raw := range op.Keys {
		if err := raw.Validate(); err != nil {
			return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
		}
	}
	if err := ov.checkFence(op.Fence, now); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	if len(op.Keys) == 0 {
		return BatchResult{}, Mutation{}, stagedCommit{}, false
	}
	var removed []objstore.Object
	var delKeys []objstore.Key
	for _, raw := range op.Keys {
		key := raw.Normalized()
		if prev, ok := ov.getObject(key); ok {
			removed = append(removed, prev)
			delKeys = append(delKeys, key)
			ov.deleteObject(key)
		}
	}
	if len(removed) == 0 {
		return BatchResult{}, Mutation{}, stagedCommit{}, false
	}
	ov.version++
	ov.logSeq++
	utcNow := now.UTC()
	rebinds := make([]leaseRebind, 0, len(removed))
	events := make([]objstore.Event, 0, len(removed))
	for _, prev := range removed {
		if prev.Lease != 0 {
			rebinds = append(rebinds, leaseRebind{key: prev.Key, oldLease: prev.Lease, detachAll: true})
		}
		events = append(events, objstore.Event{
			Type:   objstore.EventDelete,
			Object: objstore.Object{Key: prev.Key, Revision: ov.version, UpdatedAt: utcNow},
		})
	}
	mut := Mutation{Version: ov.version, LogSeq: ov.logSeq, DeleteObjects: delKeys}
	commit := stagedCommit{
		version:       ov.version,
		logSeq:        ov.logSeq,
		deleteObjects: delKeys,
		rebinds:       rebinds,
		watchBatch:    objstore.RevisionBatch{Revision: ov.version, Events: events},
	}
	return BatchResult{Count: len(removed), HasMutation: true}, mut, commit, true
}

func stageApply(ov *batchOverlay, op *BatchOp, now time.Time) (BatchResult, Mutation, stagedCommit, bool) {
	if err := objstore.ValidateChanges(op.Changes); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	if err := ov.checkFence(op.Fence, now); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	if len(op.Changes) == 0 {
		if ov.version != ov.e.version {
			ov.readOverlay = true
		}
		return BatchResult{Revision: ov.version}, Mutation{}, stagedCommit{}, false
	}
	type leasedChange struct {
		change objstore.Change
		lease  *objectLease
	}
	mutations := make([]leasedChange, 0, len(op.Changes))
	for _, ch := range op.Changes {
		key := ch.Object.Key.Normalized()
		current, exists := ov.getObject(key)
		if !ch.Unconditional && current.Revision != ch.Object.Revision {
			return BatchResult{Err: objstore.ErrConflict}, Mutation{}, stagedCommit{}, false
		}
		if ch.CheckOnly || (ch.Delete && !exists) {
			continue
		}
		mutations = append(mutations, leasedChange{change: ch})
	}
	// Validate every binding after the full read set passes, before staging
	// any object or persisted lease mutation.
	for i := range mutations {
		if id := mutations[i].change.Object.Lease; id != 0 {
			lease, err := ov.activeObjectLease(id, now)
			if err != nil {
				return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
			}
			mutations[i].lease = lease
		}
	}
	if len(mutations) == 0 {
		if ov.version != ov.e.version {
			ov.readOverlay = true
		}
		return BatchResult{Revision: ov.version}, Mutation{}, stagedCommit{}, false
	}
	utcNow := now.UTC()
	ov.version++
	ov.logSeq++
	mut := Mutation{Version: ov.version, LogSeq: ov.logSeq}
	commit := stagedCommit{
		version: ov.version,
		logSeq:  ov.logSeq,
		watchBatch: objstore.RevisionBatch{
			Revision: ov.version,
			Events:   make([]objstore.Event, 0, len(mutations)),
		},
	}
	for _, pending := range mutations {
		ch, lease := pending.change, pending.lease
		obj := ch.Object.Clone()
		obj.Key = obj.Key.Normalized()
		obj.Revision, obj.UpdatedAt = ov.version, utcNow
		prev, _ := ov.getObject(obj.Key)
		commit.rebinds = append(commit.rebinds, leaseRebind{key: obj.Key, oldLease: prev.Lease, newLease: lease, detachAll: ch.Delete})
		if lease != nil && !ov.hasPersistedLease(lease.id) {
			ov.setPersistedLease(lease.id, lease.ttl)
			record := StoredObjectLease{ID: lease.id, TTL: lease.ttl}
			mut.PutObjectLeases = append(mut.PutObjectLeases, record)
			commit.putObjectLeases = append(commit.putObjectLeases, record)
		}
		eventType := objstore.EventDelete
		if ch.Delete {
			ov.deleteObject(obj.Key)
			mut.DeleteObjects = append(mut.DeleteObjects, obj.Key)
			commit.deleteObjects = append(commit.deleteObjects, obj.Key)
		} else {
			ov.setObject(obj)
			mut.PutObjects = append(mut.PutObjects, obj)
			commit.putObjects = append(commit.putObjects, obj)
			eventType = objstore.EventPut
		}
		commit.watchBatch.Events = append(commit.watchBatch.Events, objstore.Event{Type: eventType, Object: obj})
	}
	return BatchResult{Revision: ov.version, HasMutation: true}, mut, commit, true
}

func stageRevokeLease(ov *batchOverlay, op *BatchOp, now time.Time) (BatchResult, Mutation, stagedCommit, bool) {
	if err := ov.checkFence(op.Fence, now); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	lease, err := ov.activeObjectLease(op.LeaseID, now)
	if err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	if ov.revokedLeases == nil {
		ov.revokedLeases = make(map[objstore.LeaseID]struct{})
	}
	ov.revokedLeases[lease.id] = struct{}{}

	seen := make(map[objstore.Key]struct{}, len(lease.keys))
	var removed []objstore.Object
	checkKey := func(k objstore.Key) {
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		if cur, ok := ov.getObject(k); ok && cur.Lease == lease.id {
			removed = append(removed, cur)
		}
	}
	for k := range lease.keys {
		checkKey(k)
	}
	for _, k := range ov.addedLeaseKeys[lease.id] {
		checkKey(k)
	}

	hadPersisted := ov.hasPersistedLease(lease.id)
	if len(removed) == 0 && !hadPersisted {
		return BatchResult{}, Mutation{}, stagedCommit{removeLease: lease}, true
	}

	ov.logSeq++
	mut := Mutation{LogSeq: ov.logSeq}
	commit := stagedCommit{logSeq: ov.logSeq, removeLease: lease}
	if hadPersisted {
		ov.deletePersistedLease(lease.id)
		mut.DeleteObjectLease = lease.id
		commit.deleteObjectLease = lease.id
	}
	if len(removed) > 0 {
		objstore.SortObjects(removed)
		ov.version++
		utcNow := now.UTC()
		mut.DeleteObjects = make([]objstore.Key, 0, len(removed))
		commit.deleteObjects = make([]objstore.Key, 0, len(removed))
		events := make([]objstore.Event, 0, len(removed))
		for _, prev := range removed {
			ov.deleteObject(prev.Key)
			mut.DeleteObjects = append(mut.DeleteObjects, prev.Key)
			commit.deleteObjects = append(commit.deleteObjects, prev.Key)
			events = append(events, objstore.Event{
				Type:   objstore.EventDelete,
				Object: objstore.Object{Key: prev.Key, Revision: ov.version, UpdatedAt: utcNow},
			})
		}
		commit.watchBatch = objstore.RevisionBatch{Revision: ov.version, Events: events}
	}
	mut.Version = ov.version
	commit.version = ov.version
	return BatchResult{HasMutation: true}, mut, commit, true
}

func stageAcquireLease(ov *batchOverlay, op *BatchOp) (BatchResult, Mutation, stagedCommit, bool) {
	req := op.LeaseReq
	if err := req.Validate(); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	now := req.EffectiveTime()
	prev, exists := ov.getLease(req.Name)
	if exists && prev.Holder != req.Holder && prev.ExpiresAt.After(now) {
		return BatchResult{Lease: prev, Acquired: false}, Mutation{}, stagedCommit{}, false
	}
	ov.version++
	ov.logSeq++
	next := objstore.Lease{
		Name:      req.Name,
		Holder:    req.Holder,
		Metadata:  req.Metadata,
		Token:     ov.version,
		ExpiresAt: now.Add(req.TTL),
		UpdatedAt: now,
	}
	ov.setLease(next)
	leaseCopy := next
	mut := Mutation{Version: ov.version, LogSeq: ov.logSeq, PutLease: &leaseCopy}
	commit := stagedCommit{version: ov.version, logSeq: ov.logSeq, putLease: &leaseCopy}
	return BatchResult{Lease: next, Acquired: true, HasMutation: true}, mut, commit, true
}

func stageRenewLease(ov *batchOverlay, op *BatchOp) (BatchResult, Mutation, stagedCommit, bool) {
	req := op.LeaseReq
	if err := req.Validate(); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	prev, ok := ov.getLease(req.Name)
	if !ok {
		return BatchResult{Err: objstore.ErrNotFound}, Mutation{}, stagedCommit{}, false
	}
	now := req.EffectiveTime()
	if prev.Holder != req.Holder || prev.Token != req.Token || !prev.ExpiresAt.After(now) {
		return BatchResult{Lease: prev, Acquired: false}, Mutation{}, stagedCommit{}, false
	}
	ov.logSeq++
	next := prev
	next.ExpiresAt = now.Add(req.TTL)
	next.UpdatedAt = now
	next.Metadata = req.Metadata
	ov.setLease(next)
	leaseCopy := next
	mut := Mutation{Version: ov.version, LogSeq: ov.logSeq, PutLease: &leaseCopy}
	commit := stagedCommit{version: ov.version, logSeq: ov.logSeq, putLease: &leaseCopy}
	return BatchResult{Lease: next, Acquired: true, HasMutation: true}, mut, commit, true
}

func stageReleaseLease(ov *batchOverlay, op *BatchOp) (BatchResult, Mutation, stagedCommit, bool) {
	req := op.LeaseReq
	if err := req.ValidateIdentity(); err != nil {
		return BatchResult{Err: err}, Mutation{}, stagedCommit{}, false
	}
	prev, ok := ov.getLease(req.Name)
	if !ok {
		return BatchResult{Err: objstore.ErrNotFound}, Mutation{}, stagedCommit{}, false
	}
	if prev.Holder != req.Holder || prev.Token != req.Token {
		return BatchResult{Err: objstore.ErrConflict}, Mutation{}, stagedCommit{}, false
	}
	ov.version++
	ov.logSeq++
	ov.deleteLease(req.Name)
	mut := Mutation{Version: ov.version, LogSeq: ov.logSeq, DeleteLease: req.Name}
	commit := stagedCommit{version: ov.version, logSeq: ov.logSeq, deleteLease: req.Name}
	return BatchResult{HasMutation: true}, mut, commit, true
}
