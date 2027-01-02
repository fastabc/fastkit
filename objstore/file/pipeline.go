package file

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
	"github.com/fastabc/fastkit/wal"
)

const maxWriteBatch = 64

type writeReq struct {
	op       memengine.BatchOp
	done     chan memengine.BatchResult
	promote  chan struct{}
	promoted bool
	taken    bool
}

// writePipeline coalesces concurrent Store writes into single WAL AppendBatch
// fsyncs while keeping Engine.mu unlocked across disk I/O so concurrent reads
// never stall behind fsync.
//
// Global lock order: compactMu -> pipeline.commitMu -> Engine.mu -> queueMu.
type writePipeline struct {
	store *Store

	commitMu sync.Mutex

	queueMu sync.Mutex
	pending []*writeReq
	running bool
	closed  bool
	drainCh chan struct{}
}

func newWritePipeline(s *Store) *writePipeline {
	return &writePipeline{store: s}
}

func (p *writePipeline) lockCommit() func() {
	p.commitMu.Lock()
	return p.commitMu.Unlock
}

func (p *writePipeline) closeAndDrain() {
	p.queueMu.Lock()
	if p.closed {
		ch := p.drainCh
		p.queueMu.Unlock()
		if ch != nil {
			<-ch
		}
		return
	}
	p.closed = true
	var kept []*writeReq
	for _, r := range p.pending {
		if r.promoted {
			kept = append(kept, r)
		} else {
			r.taken = true
			r.done <- memengine.BatchResult{Err: os.ErrClosed}
		}
	}
	p.pending = kept
	if !p.running {
		for _, r := range p.pending {
			r.taken = true
			r.done <- memengine.BatchResult{Err: os.ErrClosed}
		}
		p.pending = nil
		p.queueMu.Unlock()
		return
	}
	ch := make(chan struct{})
	p.drainCh = ch
	p.queueMu.Unlock()
	<-ch
}

func (p *writePipeline) submit(ctx context.Context, op memengine.BatchOp) memengine.BatchResult {
	if err := ctx.Err(); err != nil {
		return memengine.BatchResult{Err: err}
	}
	req := &writeReq{
		op:      op,
		done:    make(chan memengine.BatchResult, 1),
		promote: make(chan struct{}, 1),
	}
	p.queueMu.Lock()
	if p.closed {
		p.queueMu.Unlock()
		return memengine.BatchResult{Err: os.ErrClosed}
	}
	p.pending = append(p.pending, req)
	isLeader := !p.running
	if isLeader {
		p.running = true
		req.promoted = true
	}
	p.queueMu.Unlock()

	for {
		if isLeader {
			p.leadOneBatch()
			isLeader = false
		}
		select {
		case res := <-req.done:
			return res
		case <-req.promote:
			isLeader = true
		case <-ctx.Done():
			if p.tryCancelPending(req) {
				return memengine.BatchResult{Err: ctx.Err()}
			}
			select {
			case res := <-req.done:
				return res
			case <-req.promote:
				isLeader = true
			}
		}
	}
}

func (p *writePipeline) tryCancelPending(req *writeReq) bool {
	p.queueMu.Lock()
	defer p.queueMu.Unlock()
	if req.taken || req.promoted {
		return false
	}
	for i, cur := range p.pending {
		if cur == req {
			copy(p.pending[i:], p.pending[i+1:])
			p.pending[len(p.pending)-1] = nil
			p.pending = p.pending[:len(p.pending)-1]
			req.taken = true
			return true
		}
	}
	return false
}

func (p *writePipeline) leadOneBatch() {
	p.queueMu.Lock()
	if p.closed {
		p.failAllPendingLocked()
		p.finishRunningLocked()
		p.queueMu.Unlock()
		return
	}
	n := min(len(p.pending), maxWriteBatch)
	batch := make([]*writeReq, n)
	copy(batch, p.pending[:n])
	clear(p.pending[:n])
	p.pending = p.pending[n:]
	for _, r := range batch {
		r.taken = true
	}
	p.queueMu.Unlock()

	retryReqs := p.executeBatch(batch)

	p.queueMu.Lock()
	if len(retryReqs) > 0 {
		if p.closed {
			for _, r := range retryReqs {
				r.done <- memengine.BatchResult{Err: os.ErrClosed}
			}
		} else {
			for _, r := range retryReqs {
				r.taken = false
				r.promoted = false
			}
			p.pending = append(retryReqs, p.pending...)
		}
	}
	if p.closed {
		p.failAllPendingLocked()
		p.finishRunningLocked()
		p.queueMu.Unlock()
		return
	}
	if len(p.pending) == 0 {
		p.finishRunningLocked()
		p.queueMu.Unlock()
		return
	}
	next := p.pending[0]
	next.promoted = true
	next.promote <- struct{}{}
	p.queueMu.Unlock()
}

func (p *writePipeline) failAllPendingLocked() {
	for _, r := range p.pending {
		r.taken = true
		r.done <- memengine.BatchResult{Err: os.ErrClosed}
	}
	p.pending = nil
}

func (p *writePipeline) finishRunningLocked() {
	p.running = false
	if p.drainCh != nil {
		close(p.drainCh)
		p.drainCh = nil
	}
}

func (p *writePipeline) executeBatch(batch []*writeReq) []*writeReq {
	if len(batch) == 0 {
		return nil
	}
	s := p.store
	ops := make([]memengine.BatchOp, len(batch))
	for i, r := range batch {
		ops[i] = r.op
	}

	p.commitMu.Lock()
	defer p.commitMu.Unlock()

	if s.closed || s.log == nil {
		for _, r := range batch {
			r.done <- memengine.BatchResult{Err: os.ErrClosed}
		}
		return nil
	}

	sb, err := s.StageBatch(ops, time.Now())
	if err != nil {
		for _, r := range batch {
			r.done <- memengine.BatchResult{Err: err}
		}
		return nil
	}

	if len(sb.Mutations) == 0 {
		if sb.HasCommits() {
			s.CommitBatch(sb, false)
		}
		for i, r := range batch {
			r.done <- sb.Results[i]
		}
		return nil
	}

	records := make([]wal.Record, len(sb.Mutations))
	var totalBytes int64
	for i, mut := range sb.Mutations {
		payload, encErr := encodeMutation(mut)
		if encErr != nil {
			return p.handleRollback(batch, sb, encErr)
		}
		records[i] = wal.Record{
			Flags:      flagMutation,
			BatchCount: 1,
			Payload:    payload,
		}
		totalBytes += int64(len(payload))
	}

	if first, _, err := s.log.AppendBatch(context.Background(), records); err != nil {
		if errors.Is(err, wal.ErrCommitUncertain) {
			s.walUncertain.Store(true)
			wrapped := errors.Join(objstore.ErrCommitUncertain, err)
			if first == 0 {
				s.Lock()
				s.haltForRecoveryLocked()
				s.Unlock()
				for _, r := range batch {
					r.done <- memengine.BatchResult{Err: wrapped}
				}
				return nil
			}
			s.CommitBatch(sb, true)
			for i, r := range batch {
				if sb.Results[i].HasMutation {
					r.done <- memengine.BatchResult{Err: wrapped}
				} else {
					r.done <- sb.Results[i]
				}
			}
			return nil
		}
		return p.handleRollback(batch, sb, err)
	}

	s.CommitBatch(sb, false)
	s.walUncertain.Store(false)
	walOps := s.walOps.Add(int64(len(records)))
	walBytes := s.walBytes.Add(totalBytes)
	if walOps >= s.compactOps || walBytes >= s.compactBytes {
		s.triggerBackgroundCompact()
	}
	for i, r := range batch {
		r.done <- sb.Results[i]
	}
	return nil
}

func (p *writePipeline) handleRollback(batch []*writeReq, sb *memengine.StagedBatch, err error) []*writeReq {
	var retry []*writeReq
	for i, r := range batch {
		switch {
		case sb.Results[i].HasMutation:
			r.done <- memengine.BatchResult{Err: err}
		case sb.Results[i].ReadOverlay:
			retry = append(retry, r)
		default:
			r.done <- sb.Results[i]
		}
	}
	return retry
}

// --- Store write overrides routing through writePipeline ---

// Put implements objstore.Store through the group-commit pipeline.
func (s *Store) Put(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	res := s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpPut, Object: obj})
	return res.Obj, res.Err
}

// Create implements objstore.Store through the group-commit pipeline.
func (s *Store) Create(ctx context.Context, obj objstore.Object) (objstore.Object, error) {
	res := s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpCreate, Object: obj})
	return res.Obj, res.Err
}

// Delete implements objstore.Store through the group-commit pipeline.
func (s *Store) Delete(ctx context.Context, key objstore.Key) error {
	return s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpDelete, Key: key}).Err
}

// DeleteIfRevision implements objstore.Store through the group-commit pipeline.
func (s *Store) DeleteIfRevision(ctx context.Context, key objstore.Key, rev int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rev <= 0 {
		return objstore.ErrConflict
	}
	return s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpDelete, Key: key, Revision: rev}).Err
}

// DeleteBatch implements objstore.Store through the group-commit pipeline.
func (s *Store) DeleteBatch(ctx context.Context, keys []objstore.Key) (int, error) {
	res := s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpDeleteBatch, Keys: keys})
	return res.Count, res.Err
}

// Apply implements objstore.Store through the group-commit pipeline.
func (s *Store) Apply(ctx context.Context, changes []objstore.Change) (int64, error) {
	res := s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpApply, Changes: changes})
	return res.Revision, res.Err
}

// PutWithLease implements objstore.Store through the group-commit pipeline.
func (s *Store) PutWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	res := s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpPut, Object: obj, LeaseID: lease})
	return res.Obj, res.Err
}

// CreateWithLease implements objstore.Store through the group-commit pipeline.
func (s *Store) CreateWithLease(ctx context.Context, obj objstore.Object, lease objstore.LeaseID) (objstore.Object, error) {
	if err := ctx.Err(); err != nil {
		return objstore.Object{}, err
	}
	if lease <= 0 {
		return objstore.Object{}, objstore.ErrLeaseNotFound
	}
	res := s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpCreate, Object: obj, LeaseID: lease})
	return res.Obj, res.Err
}

// RevokeLease implements objstore.Store through the group-commit pipeline.
func (s *Store) RevokeLease(ctx context.Context, id objstore.LeaseID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id <= 0 {
		return objstore.ErrLeaseNotFound
	}
	return s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpRevokeLease, LeaseID: id}).Err
}

// AcquireLease implements objstore.LeaseStore through the group-commit pipeline.
func (s *Store) AcquireLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	res := s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpAcquireLease, LeaseReq: req})
	return res.Lease, res.Acquired, res.Err
}

// RenewLease implements objstore.LeaseStore through the group-commit pipeline.
func (s *Store) RenewLease(ctx context.Context, req objstore.LeaseRequest) (objstore.Lease, bool, error) {
	res := s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpRenewLease, LeaseReq: req})
	return res.Lease, res.Acquired, res.Err
}

// ReleaseLease implements objstore.LeaseStore through the group-commit pipeline.
func (s *Store) ReleaseLease(ctx context.Context, req objstore.LeaseRequest) error {
	return s.pipeline.submit(ctx, memengine.BatchOp{Kind: memengine.OpReleaseLease, LeaseReq: req}).Err
}

// Fenced returns a leader-fenced Store view whose writes also coalesce through
// the group-commit pipeline.
func (s *Store) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return fencedFileStore{
		Store:  s,
		fenced: s.Engine.Fenced(source),
		source: source,
	}
}
