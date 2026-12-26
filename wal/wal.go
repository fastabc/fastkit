package wal

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/fastabc/fastkit/fsx"
)

var (
	// ErrCorrupt indicates a checksum mismatch, invalid header, sequence
	// regression, or non-tail truncation. Callers must fail closed.
	ErrCorrupt = errors.New("wal: corrupt log")

	// ErrCommitUncertain indicates record bytes were flushed to the segment
	// file, but parent-directory durability (SyncDir) could not be confirmed.
	// The record may be visible after restart; reconcile before retrying.
	ErrCommitUncertain = errors.New("wal: commit durability uncertain")

	// ErrRecordTooLarge indicates a single record exceeds MaxRecordBytes.
	ErrRecordTooLarge = errors.New("wal: record exceeds size limit")

	// ErrClosed is returned on operations after Close.
	ErrClosed = errors.New("wal: closed")
)

// SyncMode controls fsync behavior on Append / AppendBatch.
type SyncMode uint8

const (
	// SyncAlways fsyncs every committed group before returning (default).
	SyncAlways SyncMode = iota
	// SyncNone skips fsync (only for tests or explicitly ephemeral buffers).
	SyncNone
)

// SegmentMeta describes one sealed segment or the active tail segment.
type SegmentMeta struct {
	FileName string
	FirstSeq uint64
	LastSeq  uint64
	Size     int64
	Records  int
}

// Stats summarizes current WAL disk usage and segment count.
type Stats struct {
	Segments    int
	ActiveBytes int64
	TotalBytes  int64
	LastSeq     uint64
}

// Options configures a rolling CRC32C WAL directory.
type Options struct {
	// SegmentMaxBytes triggers rotation when the active segment reaches this
	// size (default 16 MiB). Set <= 0 to use the default.
	SegmentMaxBytes int64
	// MaxRecordBytes bounds one frame payload (default 16 MiB, hard cap 64 MiB).
	MaxRecordBytes int
	// SyncMode controls durability (default SyncAlways).
	SyncMode SyncMode
	// GroupCommitMaxBatch bounds concurrent callers coalesced into one fsync
	// (default 64; set 1 to disable coalescing).
	GroupCommitMaxBatch int
	// GroupCommitMaxWait optionally delays briefly to coalesce more callers
	// when the queue drains (default 0: zero artificial latency).
	GroupCommitMaxWait time.Duration
	// NextSeq overrides the initial sequence when bootstrapping an empty WAL
	// (default 1). Ignored when existing segments are present.
	NextSeq uint64
	// OnSegmentSealed is invoked synchronously when a segment is sealed before
	// rotating to a new segment. Must not call back into Log write methods.
	OnSegmentSealed func(SegmentMeta) error

	// Optional durability hooks for fault-injection tests.
	SyncFile func(*os.File) error
	SyncDir  func(string) error
}

// Record is one durable frame read from or written to the WAL.
type Record struct {
	Seq        uint64
	Flags      uint16
	BatchCount uint32
	Payload    []byte
}

type commitReq struct {
	ctx     context.Context
	records []Record
	done    chan commitResp
}

type commitResp struct {
	firstSeq uint64
	lastSeq  uint64
	err      error
}

// Log is a concurrency-safe, exclusive-locked, rolling CRC32C WAL.
type Log struct {
	dir     string
	root    *os.Root
	lock    *fsx.Lock
	opts    Options
	syncF   func(*os.File) error
	syncDir func(string) error

	qMu     sync.Mutex
	qCond   *sync.Cond
	queue   []*commitReq
	writing bool
	closed  bool

	ioMu       sync.Mutex
	segments   []SegmentMeta
	activeFile *os.File
	activeSize int64
	dirSynced  bool
	lastSeq    uint64
	nextSeq    uint64
	writeBuf   []byte
}

// Open opens or initializes a WAL inside dir (must be an absolute, non-symlink
// path with mode 0700 on Unix). Existing segments are verified before returning;
// an incomplete trailing frame at EOF of the active tail segment is truncated.
func Open(dir string, opts Options) (*Log, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("wal: absolute private directory required")
	}
	cleaned := filepath.Clean(dir)
	if cleaned == filepath.Dir(cleaned) {
		return nil, errors.New("wal: filesystem root cannot be used as WAL directory")
	}
	if err := os.MkdirAll(cleaned, 0o700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(cleaned)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !privateDirModeOK(st.Mode()) {
		return nil, errors.New("wal: directory must not be a symlink and must have mode 0700")
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = root.Close()
		}
	}()
	openedInfo, err := root.Stat(".")
	if err != nil || !os.SameFile(st, openedInfo) || !privateDirModeOK(openedInfo.Mode()) {
		return nil, errors.New("wal: directory changed during open")
	}
	lock, err := fsx.AcquireDirLockAt(root)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !keep {
			_ = lock.Release()
		}
	}()

	cfg := normalizeOptions(opts)
	l := &Log{
		dir:     resolved,
		root:    root,
		lock:    lock,
		opts:    cfg,
		syncF:   cfg.SyncFile,
		syncDir: cfg.SyncDir,
		nextSeq: max(uint64(1), cfg.NextSeq),
	}
	l.qCond = sync.NewCond(&l.qMu)
	if err := l.recoverLocked(); err != nil {
		if l.activeFile != nil {
			_ = l.activeFile.Close()
		}
		return nil, err
	}
	keep = true
	return l, nil
}

func normalizeOptions(opts Options) Options {
	if opts.SegmentMaxBytes <= 0 {
		opts.SegmentMaxBytes = defaultSegmentMaxBytes
	}
	if opts.MaxRecordBytes <= 0 {
		opts.MaxRecordBytes = defaultMaxRecordBytes
	}
	if opts.MaxRecordBytes > hardMaxRecordBytes {
		opts.MaxRecordBytes = hardMaxRecordBytes
	}
	if opts.GroupCommitMaxBatch <= 0 {
		opts.GroupCommitMaxBatch = defaultGroupMaxBatch
	}
	if opts.SyncFile == nil {
		opts.SyncFile = (*os.File).Sync
	}
	if opts.SyncDir == nil {
		opts.SyncDir = syncDirPath
	}
	return opts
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

// AppendBatch durably commits one or more records atomically in a single
// sequential write+fsync, returning the first and last assigned sequences.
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
	l.queue = append(l.queue, req)
	isLeader := !l.writing
	if isLeader {
		l.writing = true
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
			time.Sleep(l.opts.GroupCommitMaxWait)
			if extra := l.popExtraLocked(l.opts.GroupCommitMaxBatch - len(batch)); len(extra) > 0 {
				batch = append(batch, extra...)
			}
		}
		l.ioMu.Lock()
		l.writeGroupLocked(batch)
		l.ioMu.Unlock()
	}
}

func (l *Log) popCommitBatch() []*commitReq {
	l.qMu.Lock()
	defer l.qMu.Unlock()
	for len(l.queue) > 0 {
		n := min(len(l.queue), l.opts.GroupCommitMaxBatch)
		raw := make([]*commitReq, n)
		copy(raw, l.queue[:n])
		clear(l.queue[:n])
		l.queue = l.queue[n:]
		if len(l.queue) == 0 {
			l.queue = l.queue[:0]
		}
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

func (l *Log) popExtraLocked(limit int) []*commitReq {
	if limit <= 0 {
		return nil
	}
	l.qMu.Lock()
	defer l.qMu.Unlock()
	if len(l.queue) == 0 {
		return nil
	}
	n := min(len(l.queue), limit)
	raw := make([]*commitReq, n)
	copy(raw, l.queue[:n])
	clear(l.queue[:n])
	l.queue = l.queue[n:]
	if len(l.queue) == 0 {
		l.queue = l.queue[:0]
	}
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

func (l *Log) writeGroupLocked(batch []*commitReq) {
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

	// Rotate before writing if the current segment already holds data and
	// appending this group would cross SegmentMaxBytes.
	if l.activeFile != nil && l.activeSize > segmentHeaderBytes && l.activeSize+totalBytes > l.opts.SegmentMaxBytes {
		if err := l.sealActiveLocked(); err != nil {
			failAll(err)
			return
		}
	}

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
			failAll(err)
			return
		}
		prevSize = 0
	} else {
		f = l.activeFile
		prevSize = l.activeSize
		if _, err = f.Seek(prevSize, io.SeekStart); err != nil {
			failAll(err)
			return
		}
	}

	if _, err = f.Write(l.writeBuf); err == nil && l.opts.SyncMode == SyncAlways {
		err = l.syncF(f)
	}
	if err != nil {
		if createdSeg {
			_ = f.Close()
			_ = l.root.Remove(newSegName)
		} else {
			_ = f.Truncate(prevSize)
			_, _ = f.Seek(prevSize, io.SeekStart)
		}
		failAll(err)
		return
	}

	// Commit succeeded on the segment file; update in-memory state.
	newSize := prevSize + int64(len(l.writeBuf))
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

func (l *Log) sealActiveLocked() error {
	if l.activeFile == nil {
		return nil
	}
	err := l.activeFile.Close()
	l.activeFile = nil
	l.activeSize = 0
	if err != nil {
		return err
	}
	if len(l.segments) > 0 && l.opts.OnSegmentSealed != nil {
		return l.opts.OnSegmentSealed(l.segments[len(l.segments)-1])
	}
	return nil
}

// Replay streams committed records with Seq >= fromSeq in ascending order.
// fn receives an owned Payload slice and must not invoke Log write methods.
func (l *Log) Replay(fromSeq uint64, fn func(Record) error) error {
	if fn == nil {
		return errors.New("wal: replay callback required")
	}
	l.qMu.Lock()
	closed := l.closed
	l.qMu.Unlock()
	if closed {
		return ErrClosed
	}

	l.ioMu.Lock()
	defer l.ioMu.Unlock()

	for _, seg := range l.segments {
		if seg.LastSeq < fromSeq {
			continue
		}
		if err := l.replaySegmentLocked(seg, fromSeq, fn); err != nil {
			return err
		}
	}
	return nil
}

// Rotate seals the current non-empty active segment (invoking OnSegmentSealed
// when configured) so subsequent TruncateBefore calls can reclaim it after a
// checkpoint without waiting for SegmentMaxBytes. Safe to call when idle or
// already rotated (no-op).
func (l *Log) Rotate() error {
	l.qMu.Lock()
	closed := l.closed
	l.qMu.Unlock()
	if closed {
		return ErrClosed
	}

	l.ioMu.Lock()
	defer l.ioMu.Unlock()

	if l.activeFile == nil || l.activeSize <= segmentHeaderBytes {
		return nil
	}
	if !l.dirSynced && l.opts.SyncMode == SyncAlways {
		if syncErr := l.syncDir(l.dir); syncErr != nil {
			return errors.Join(ErrCommitUncertain, syncErr)
		}
		l.dirSynced = true
	}
	return l.sealActiveLocked()
}

// TruncateBefore deletes sealed segments whose LastSeq < minKeepSeq and syncs
// the directory. An open active tail segment is never removed until sealed via
// SegmentMaxBytes rotation or Rotate().
func (l *Log) TruncateBefore(minKeepSeq uint64) (int, error) {
	l.qMu.Lock()
	closed := l.closed
	l.qMu.Unlock()
	if closed {
		return 0, ErrClosed
	}

	l.ioMu.Lock()
	defer l.ioMu.Unlock()

	limit := len(l.segments)
	if l.activeFile != nil {
		limit-- // keep the currently open active tail segment
	}
	if limit <= 0 {
		return 0, nil
	}
	removed := 0
	for removed < limit && l.segments[removed].LastSeq < minKeepSeq {
		if err := l.root.Remove(l.segments[removed].FileName); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, err
		}
		removed++
	}
	if removed == 0 {
		return 0, nil
	}
	l.segments = append(l.segments[:0], l.segments[removed:]...)
	if l.opts.SyncMode == SyncAlways {
		if err := l.syncDir(l.dir); err != nil {
			return removed, errors.Join(ErrCommitUncertain, err)
		}
	}
	return removed, nil
}

// Reset removes all segments and starts future appends at nextSeq (or
// LastSeq+1 when nextSeq == 0). Call only after a durable checkpoint snapshot
// covers all prior WAL records.
func (l *Log) Reset(nextSeq uint64) error {
	l.qMu.Lock()
	closed := l.closed
	l.qMu.Unlock()
	if closed {
		return ErrClosed
	}

	l.ioMu.Lock()
	defer l.ioMu.Unlock()

	var errs []error
	if l.activeFile != nil {
		if err := l.activeFile.Close(); err != nil {
			errs = append(errs, err)
		}
		l.activeFile = nil
		l.activeSize = 0
	}
	for _, seg := range l.segments {
		if err := l.root.Remove(seg.FileName); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	l.segments = nil
	l.dirSynced = false
	if nextSeq > 0 {
		l.nextSeq = nextSeq
		if nextSeq > 1 {
			l.lastSeq = nextSeq - 1
		} else {
			l.lastSeq = 0
		}
	} else {
		l.nextSeq = l.lastSeq + 1
	}
	if l.opts.SyncMode == SyncAlways {
		if err := l.syncDir(l.dir); err != nil {
			errs = append(errs, errors.Join(ErrCommitUncertain, err))
		}
	}
	return errors.Join(errs...)
}

// LastSeq returns the highest durably committed sequence (0 if empty).
func (l *Log) LastSeq() uint64 {
	l.ioMu.Lock()
	defer l.ioMu.Unlock()
	return l.lastSeq
}

// Segments returns a snapshot copy of all segment metadata sorted by FirstSeq.
func (l *Log) Segments() []SegmentMeta {
	l.ioMu.Lock()
	defer l.ioMu.Unlock()
	return slices.Clone(l.segments)
}

// Stats returns current disk usage and segment counters.
func (l *Log) Stats() Stats {
	l.ioMu.Lock()
	defer l.ioMu.Unlock()
	st := Stats{
		Segments:    len(l.segments),
		ActiveBytes: l.activeSize,
		LastSeq:     l.lastSeq,
	}
	for _, seg := range l.segments {
		st.TotalBytes += seg.Size
	}
	return st
}

// Close drains in-flight group commits, closes the active file and root, and
// releases the directory lock. Idempotent.
func (l *Log) Close() error {
	if l == nil {
		return nil
	}
	l.qMu.Lock()
	if l.closed {
		for l.writing {
			l.qCond.Wait()
		}
		l.qMu.Unlock()
		return nil
	}
	l.closed = true
	for l.writing {
		l.qCond.Wait()
	}
	l.qMu.Unlock()

	l.ioMu.Lock()
	defer l.ioMu.Unlock()

	var errs []error
	if l.activeFile != nil {
		if err := l.activeFile.Close(); err != nil {
			errs = append(errs, err)
		}
		l.activeFile = nil
		l.activeSize = 0
	}
	if l.root != nil {
		if err := l.root.Close(); err != nil {
			errs = append(errs, err)
		}
		l.root = nil
	}
	if l.lock != nil {
		if err := l.lock.Release(); err != nil {
			errs = append(errs, err)
		}
		l.lock = nil
	}
	return errors.Join(errs...)
}
