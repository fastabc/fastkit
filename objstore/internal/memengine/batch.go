package memengine

import (
	"os"
	"time"

	"github.com/fastabc/fastkit/objstore"
)

// BatchOpKind identifies one write operation submitted to StageBatch.
type BatchOpKind uint8

const (
	OpPut BatchOpKind = iota + 1
	OpCreate
	OpDelete
	OpDeleteBatch
	OpApply
	OpRevokeLease
	OpAcquireLease
	OpRenewLease
	OpReleaseLease
)

// BatchOp describes one store or lease write to stage in a group-commit batch.
type BatchOp struct {
	Kind     BatchOpKind
	Object   objstore.Object
	Key      objstore.Key
	Keys     []objstore.Key
	Changes  []objstore.Change
	Revision int64
	LeaseID  objstore.LeaseID
	LeaseReq objstore.LeaseRequest
	Fence    *objstore.FenceToken
}

// BatchResult holds the outcome of one BatchOp.
type BatchResult struct {
	Obj         objstore.Object
	Count       int
	Revision    int64
	Lease       objstore.Lease
	Acquired    bool
	Err         error
	HasMutation bool
	ReadOverlay bool
}

type leaseRebind struct {
	key       objstore.Key
	oldLease  objstore.LeaseID
	newLease  *objectLease
	detachAll bool
}

type stagedCommit struct {
	version           int64
	logSeq            int64
	putObjects        []objstore.Object
	deleteObjects     []objstore.Key
	rebinds           []leaseRebind
	putLease          *objstore.Lease
	deleteLease       string
	putObjectLease    *StoredObjectLease
	putObjectLeases   []StoredObjectLease
	deleteObjectLease objstore.LeaseID
	removeLease       *objectLease
	watchBatch        objstore.RevisionBatch
}

// StagedBatch captures validated mutations ready to be durably appended to WAL
// without holding Engine.mu, followed by CommitBatch once persisted.
type StagedBatch struct {
	Results   []BatchResult
	Mutations []Mutation
	commits   []stagedCommit
}

// HasCommits reports whether CommitBatch must be called even when no WAL
// mutations were emitted (for example, revoking an unpersisted object lease).
func (sb *StagedBatch) HasCommits() bool {
	return sb != nil && len(sb.commits) > 0
}

type batchOverlay struct {
	e               *Engine
	version         int64
	logSeq          int64
	objects         map[objstore.Key]*objstore.Object
	leases          map[string]*objstore.Lease
	persistedLeases map[objstore.LeaseID]time.Duration
	revokedLeases   map[objstore.LeaseID]struct{}
	addedLeaseKeys  map[objstore.LeaseID][]objstore.Key
	readOverlay     bool
}

func newBatchOverlay(e *Engine) *batchOverlay {
	return &batchOverlay{
		e:       e,
		version: e.version,
		logSeq:  e.logSeq,
	}
}

func (ov *batchOverlay) getObject(key objstore.Key) (objstore.Object, bool) {
	if ov.objects != nil {
		if ptr, ok := ov.objects[key]; ok {
			ov.readOverlay = true
			if ptr == nil {
				return objstore.Object{}, false
			}
			return *ptr, true
		}
	}
	obj, ok := ov.e.objects[key]
	return obj, ok
}

func (ov *batchOverlay) setObject(obj objstore.Object) {
	if ov.objects == nil {
		ov.objects = make(map[objstore.Key]*objstore.Object)
	}
	copyObj := obj
	ov.objects[obj.Key] = &copyObj
	if obj.Lease != 0 {
		if ov.addedLeaseKeys == nil {
			ov.addedLeaseKeys = make(map[objstore.LeaseID][]objstore.Key)
		}
		ov.addedLeaseKeys[obj.Lease] = append(ov.addedLeaseKeys[obj.Lease], obj.Key)
	}
}

func (ov *batchOverlay) deleteObject(key objstore.Key) {
	if ov.objects == nil {
		ov.objects = make(map[objstore.Key]*objstore.Object)
	}
	ov.objects[key] = nil
}

func (ov *batchOverlay) getLease(name string) (objstore.Lease, bool) {
	if ov.leases != nil {
		if ptr, ok := ov.leases[name]; ok {
			ov.readOverlay = true
			if ptr == nil {
				return objstore.Lease{}, false
			}
			return *ptr, true
		}
	}
	l, ok := ov.e.leases[name]
	return l, ok
}

func (ov *batchOverlay) setLease(l objstore.Lease) {
	if ov.leases == nil {
		ov.leases = make(map[string]*objstore.Lease)
	}
	copyLease := l
	ov.leases[l.Name] = &copyLease
}

func (ov *batchOverlay) deleteLease(name string) {
	if ov.leases == nil {
		ov.leases = make(map[string]*objstore.Lease)
	}
	ov.leases[name] = nil
}

func (ov *batchOverlay) hasPersistedLease(id objstore.LeaseID) bool {
	if ov.persistedLeases != nil {
		if ttl, ok := ov.persistedLeases[id]; ok {
			ov.readOverlay = true
			return ttl > 0
		}
	}
	_, ok := ov.e.persistedLeases[id]
	return ok
}

func (ov *batchOverlay) setPersistedLease(id objstore.LeaseID, ttl time.Duration) {
	if ov.persistedLeases == nil {
		ov.persistedLeases = make(map[objstore.LeaseID]time.Duration)
	}
	ov.persistedLeases[id] = ttl
}

func (ov *batchOverlay) deletePersistedLease(id objstore.LeaseID) {
	if ov.persistedLeases == nil {
		ov.persistedLeases = make(map[objstore.LeaseID]time.Duration)
	}
	ov.persistedLeases[id] = 0
}

func (ov *batchOverlay) activeObjectLease(id objstore.LeaseID, now time.Time) (*objectLease, error) {
	if id <= 0 {
		return nil, objstore.ErrLeaseNotFound
	}
	if ov.revokedLeases != nil {
		if _, revoked := ov.revokedLeases[id]; revoked {
			ov.readOverlay = true
			return nil, objstore.ErrLeaseNotFound
		}
	}
	lease := ov.e.objectLeases[id]
	if lease == nil || !now.Before(lease.expiresAt) {
		return nil, objstore.ErrLeaseNotFound
	}
	return lease, nil
}

func (ov *batchOverlay) checkFence(token *objstore.FenceToken, now time.Time) error {
	if token == nil {
		return nil
	}
	if token.Name == "" || token.Holder == "" {
		return &objstore.FenceError{}
	}
	lease, ok := ov.getLease(token.Name)
	if !ok {
		return &objstore.FenceError{}
	}
	if token.Token <= 0 || lease.Holder != token.Holder || lease.Token != token.Token || !lease.ExpiresAt.After(now.UTC()) {
		return &objstore.FenceError{Metadata: lease.Metadata}
	}
	return nil
}

// StageBatch validates and stages ops against Engine's committed state under
// RLock (never blocking concurrent reads on disk I/O). Callers must externally
// serialize writers (e.g. via file.Store's commitMu) between StageBatch and
// CommitBatch.
func (e *Engine) StageBatch(ops []BatchOp, now time.Time) (*StagedBatch, error) {
	e.mu.RLock()
	if !e.canReadFastLocked(now) {
		e.mu.RUnlock()
		e.mu.Lock()
		err := e.ensureReadyLocked(now)
		e.mu.Unlock()
		if err != nil {
			return nil, err
		}
		e.mu.RLock()
		if e.closed {
			e.mu.RUnlock()
			return nil, os.ErrClosed
		}
	}
	defer e.mu.RUnlock()

	ov := newBatchOverlay(e)
	sb := &StagedBatch{
		Results: make([]BatchResult, len(ops)),
	}
	for i := range ops {
		ov.readOverlay = false
		res, mut, commit, hasCommit := stageOneOp(ov, &ops[i], now)
		if !res.HasMutation && (ov.readOverlay || hasCommit) {
			res.ReadOverlay = true
		}
		sb.Results[i] = res
		if res.HasMutation {
			sb.Mutations = append(sb.Mutations, mut)
		}
		if hasCommit {
			sb.commits = append(sb.commits, commit)
		}
	}
	return sb, nil
}

// CommitBatch applies a previously staged batch under Engine's write lock in
// microseconds. When uncertain is true (e.g. ErrCommitUncertain), memory state
// is retained and watches are invalidated instead of broadcast.
func (e *Engine) CommitBatch(sb *StagedBatch, uncertain bool) {
	if sb == nil || len(sb.commits) == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	leasesChanged := false
	for i := range sb.commits {
		c := &sb.commits[i]
		if c.version > e.version {
			e.version = c.version
		}
		if c.logSeq > e.logSeq {
			e.logSeq = c.logSeq
		}
		for _, obj := range c.putObjects {
			e.putIndexLocked(obj)
		}
		for _, key := range c.deleteObjects {
			e.deleteIndexLocked(key)
		}
		for _, rb := range c.rebinds {
			if rb.detachAll {
				e.detachKeyFromLeaseLocked(rb.key, rb.oldLease)
			} else {
				e.rebindObjectLeaseLocked(rb.key, rb.oldLease, rb.newLease)
			}
		}
		if c.putLease != nil {
			e.leases[c.putLease.Name] = *c.putLease
		}
		if c.deleteLease != "" {
			delete(e.leases, c.deleteLease)
		}
		if c.putObjectLease != nil {
			e.persistedLeases[c.putObjectLease.ID] = c.putObjectLease.TTL
		}
		for _, lease := range c.putObjectLeases {
			e.persistedLeases[lease.ID] = lease.TTL
		}
		if c.deleteObjectLease != 0 {
			delete(e.persistedLeases, c.deleteObjectLease)
		}
		if c.removeLease != nil {
			e.removeObjectLeaseLocked(c.removeLease)
			leasesChanged = true
		}
		if !uncertain && len(c.watchBatch.Events) > 0 {
			e.broadcastRevisionLocked(c.watchBatch)
		}
	}
	if uncertain {
		e.invalidateWatchesLocked()
	}
	if leasesChanged {
		e.rescheduleLeaseTimerLocked(time.Now())
	}
}
