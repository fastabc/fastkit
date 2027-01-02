package wal

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"time"
)

const (
	maxRetainedWriteBuf = 256 << 10
	maxIdleQueueCap     = 1024
)

// commitQueue is an O(1) circular ring queue for pending group-commit requests.
type commitQueue struct {
	buf   []*commitReq
	head  int
	count int
}

func (q *commitQueue) len() int { return q.count }

func (q *commitQueue) push(req *commitReq) {
	if q.count == len(q.buf) {
		newCap := max(len(q.buf)*2, 16)
		next := make([]*commitReq, newCap)
		if q.count > 0 {
			first := copy(next, q.buf[q.head:])
			copy(next[first:], q.buf[:q.head])
		}
		q.buf = next
		q.head = 0
	}
	idx := (q.head + q.count) % len(q.buf)
	q.buf[idx] = req
	q.count++
}

func (q *commitQueue) popN(limit int) []*commitReq {
	n := min(q.count, limit)
	if n <= 0 {
		return nil
	}
	out := make([]*commitReq, n)
	for i := range n {
		idx := (q.head + i) % len(q.buf)
		out[i] = q.buf[idx]
		q.buf[idx] = nil
	}
	q.head = (q.head + n) % len(q.buf)
	q.count -= n
	if q.count == 0 {
		q.head = 0
		if len(q.buf) > maxIdleQueueCap {
			q.buf = nil
		}
	}
	return out
}

// Append durably commits one record, assigning a strictly increasing Seq.
// Concurrent callers are automatically coalesced via Group Commit.
func (l *Log) Append(ctx context.Context, payload []byte, flags uint16, batchCount uint32) (uint64, error) {
	first, _, err := l.AppendBatch(ctx, []Record{{
		Flags:      flags,
		BatchCount: batchCount,
		Payload:    payload,
	}})
	return first, err
}

// AppendBatch validates all records before enqueue and assigns contiguous
// sequence numbers in one group write. SyncAlways syncs the group before
// acknowledging success. WAL v1 has per-frame, not multi-frame, recovery:
// an interrupted write can leave a complete prefix. Encode an atomic logical
// transaction into one record within MaxRecordBytes.
func (l *Log) AppendBatch(ctx context.Context, records []Record) (uint64, uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if len(records) == 0 {
		return 0, 0, errors.New("wal: empty record batch")
	}
	for _, r := range records {
		if len(r.Payload) > l.opts.MaxRecordBytes {
			return 0, 0, ErrRecordTooLarge
		}
	}

	req := &commitReq{
		ctx:     ctx,
		records: records,
		done:    make(chan commitResp, 1),
	}

	l.qMu.Lock()
	if l.closed {
		l.qMu.Unlock()
		return 0, 0, ErrClosed
	}
	l.queue.push(req)
	isLeader := !l.writing
	if isLeader {
		l.writing = true
	} else if l.opts.GroupCommitMaxWait > 0 {
		l.qCond.Broadcast()
	}
	l.qMu.Unlock()

	if isLeader {
		l.drainGroupCommits()
	}

	resp := <-req.done
	return resp.firstSeq, resp.lastSeq, resp.err
}

func (l *Log) drainGroupCommits() {
	for {
		batch := l.popCommitBatch()
		if len(batch) == 0 {
			return
		}
		if l.opts.GroupCommitMaxWait > 0 && len(batch) < l.opts.GroupCommitMaxBatch {
			if extra := l.waitForExtra(l.opts.GroupCommitMaxBatch - len(batch)); len(extra) > 0 {
				batch = append(batch, extra...)
			}
		}
		l.writeGroup(batch)
	}
}

func (l *Log) popCommitBatch() []*commitReq {
	l.qMu.Lock()
	defer l.qMu.Unlock()
	for l.queue.len() > 0 {
		raw := l.queue.popN(l.opts.GroupCommitMaxBatch)
		active := raw[:0]
		for _, req := range raw {
			if err := req.ctx.Err(); err != nil {
				req.done <- commitResp{err: err}
				continue
			}
			active = append(active, req)
		}
		if len(active) > 0 {
			return active
		}
	}
	l.writing = false
	l.qCond.Broadcast()
	return nil
}

func (l *Log) waitForExtra(limit int) []*commitReq {
	if limit <= 0 {
		return nil
	}
	l.qMu.Lock()
	defer l.qMu.Unlock()
	if l.queue.len() < limit && !l.closed {
		done := false
		timer := time.AfterFunc(l.opts.GroupCommitMaxWait, func() {
			l.qMu.Lock()
			done = true
			l.qCond.Broadcast()
			l.qMu.Unlock()
		})
		for !done && !l.closed && l.queue.len() < limit {
			l.qCond.Wait()
		}
		timer.Stop()
	}
	if l.queue.len() == 0 {
		return nil
	}
	raw := l.queue.popN(limit)
	active := raw[:0]
	for _, req := range raw {
		if err := req.ctx.Err(); err != nil {
			req.done <- commitResp{err: err}
			continue
		}
		active = append(active, req)
	}
	return active
}

func (l *Log) writeGroup(batch []*commitReq) {
	failAll := func(err error) {
		for _, req := range batch {
			req.done <- commitResp{err: err}
		}
	}

	var (
		totalBytes   int64
		totalRecords int
	)
	for _, req := range batch {
		for _, r := range req.records {
			totalBytes += int64(frameHeaderBytes) + int64(len(r.Payload))
			totalRecords++
		}
	}

	// Check the entire group before rotating; also recheck after an unlocked
	// rotation callback because a concurrent Reset may change the watermark.
	lockGroup := func() error {
		if err := l.lockIO(); err != nil {
			return err
		}
		if l.nextSeq == 0 || uint64(totalRecords-1) > math.MaxUint64-l.nextSeq {
			l.ioMu.Unlock()
			return errors.New("wal: sequence space exhausted")
		}
		return nil
	}
	if err := lockGroup(); err != nil {
		failAll(err)
		return
	}

	// Rotate before writing if the current segment already holds data and
	// appending this group would cross SegmentMaxBytes. Invoke OnSegmentSealed
	// outside ioMu so read-only Stats/Segments/LastSeq callbacks never deadlock.
	if l.activeFile != nil && l.activeSize > segmentHeaderBytes && l.activeSize+totalBytes > l.opts.SegmentMaxBytes {
		sealed, hasSealed, err := l.sealActiveLocked()
		if err != nil {
			l.ioMu.Unlock()
			failAll(err)
			return
		}
		if hasSealed && l.opts.OnSegmentSealed != nil {
			l.ioMu.Unlock()
			cbErr := l.opts.OnSegmentSealed(sealed)
			if cbErr != nil {
				failAll(cbErr)
				return
			}
			if err := lockGroup(); err != nil {
				failAll(err)
				return
			}
		}
	}
	defer l.ioMu.Unlock()

	createdSeg := false
	newSegName := ""
	segFirstSeq := l.nextSeq
	l.writeBuf = l.writeBuf[:0]
	if l.activeFile == nil {
		createdSeg = true
		newSegName = segmentFileName(segFirstSeq)
		l.writeBuf = encodeSegmentHeader(l.writeBuf)
	}

	type seqRange struct{ first, last uint64 }
	ranges := make([]seqRange, len(batch))
	curSeq := l.nextSeq
	for i, req := range batch {
		first := curSeq
		for _, r := range req.records {
			r.Seq = curSeq
			l.writeBuf = appendEncodedFrame(l.writeBuf, r)
			curSeq++
		}
		ranges[i] = seqRange{first: first, last: curSeq - 1}
	}

	var (
		f        *os.File
		prevSize int64
		err      error
	)
	if createdSeg {
		f, err = l.root.OpenFile(newSegName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err != nil {
			l.shrinkWriteBufLocked()
			failAll(err)
			return
		}
		prevSize = 0
	} else {
		f = l.activeFile
		prevSize = l.activeSize
		if _, err = f.Seek(prevSize, io.SeekStart); err != nil {
			l.shrinkWriteBufLocked()
			failAll(err)
			return
		}
	}

	_, writeErr := f.Write(l.writeBuf)
	err = writeErr
	if err == nil && l.opts.SyncMode == SyncAlways {
		l.syncCalls.Add(1)
		err = l.syncF(f)
	}
	writtenBytes := int64(len(l.writeBuf))
	l.shrinkWriteBufLocked()

	if err != nil {
		var rollbackErr error
		if createdSeg {
			rollbackErr = errors.Join(f.Close(), l.root.Remove(newSegName))
			if rollbackErr == nil && l.opts.SyncMode == SyncAlways {
				rollbackErr = l.syncDir(l.dir)
			}
		} else {
			rollbackErr = f.Truncate(prevSize)
			if rollbackErr == nil && l.opts.SyncMode == SyncAlways {
				l.syncCalls.Add(1)
				rollbackErr = l.syncF(f)
			}
		}
		if rollbackErr != nil {
			// No receipt is issued. Do not reuse sequences, rotate, or compact
			// around bytes whose final state is unknown; Open revalidates them.
			l.rollbackErr = errors.Join(ErrCommitUncertain, err, rollbackErr)
			failAll(l.rollbackErr)
			return
		}
		failAll(err)
		return
	}

	// Commit succeeded on the segment file; update in-memory state.
	newSize := prevSize + writtenBytes
	if createdSeg {
		l.activeFile = f
		l.activeSize = newSize
		l.dirSynced = false
		l.segments = append(l.segments, SegmentMeta{
			FileName: newSegName,
			FirstSeq: segFirstSeq,
			LastSeq:  curSeq - 1,
			Size:     newSize,
			Records:  totalRecords,
		})
	} else {
		l.activeSize = newSize
		tail := &l.segments[len(l.segments)-1]
		tail.LastSeq = curSeq - 1
		tail.Size = newSize
		tail.Records += totalRecords
	}
	l.lastSeq = curSeq - 1
	l.nextSeq = curSeq
	l.lastSeqAtomic.Store(l.lastSeq)
	l.groupCommits.Add(1)
	l.recordsAppended.Add(uint64(totalRecords))

	var dirErr error
	if !l.dirSynced && l.opts.SyncMode == SyncAlways {
		if syncErr := l.syncDir(l.dir); syncErr != nil {
			dirErr = errors.Join(ErrCommitUncertain, syncErr)
		} else {
			l.dirSynced = true
		}
	}

	for i, req := range batch {
		req.done <- commitResp{
			firstSeq: ranges[i].first,
			lastSeq:  ranges[i].last,
			err:      dirErr,
		}
	}
}

func (l *Log) shrinkWriteBufLocked() {
	if cap(l.writeBuf) > maxRetainedWriteBuf {
		l.writeBuf = nil
	} else {
		l.writeBuf = l.writeBuf[:0]
	}
}

func (l *Log) sealActiveLocked() (SegmentMeta, bool, error) {
	if l.activeFile == nil {
		return SegmentMeta{}, false, nil
	}
	err := l.activeFile.Close()
	l.activeFile = nil
	l.activeSize = 0
	if err != nil {
		return SegmentMeta{}, false, err
	}
	if len(l.segments) > 0 {
		return l.segments[len(l.segments)-1], true, nil
	}
	return SegmentMeta{}, false, nil
}
