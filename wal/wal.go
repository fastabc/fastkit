package wal

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fastabc/fastkit/fsx"
)

var (
	// ErrCorrupt indicates a checksum mismatch, invalid header, sequence
	// regression, or non-tail truncation. Callers must fail closed.
	ErrCorrupt = errors.New("wal: corrupt log")

	// ErrCommitUncertain indicates record bytes were flushed to the segment
	// file, but durability or rollback could not be confirmed.
	// A nonzero sequence receipt means the record is visible. Without a
	// sequence receipt rollback was not confirmed: close and reopen to
	// reconcile the log before performing any other I/O.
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

// Stats summarizes current WAL disk usage, segment count, and commit metrics.
type Stats struct {
	Segments        int
	ActiveBytes     int64
	TotalBytes      int64
	LastSeq         uint64
	SyncCalls       uint64
	GroupCommits    uint64
	RecordsAppended uint64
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
	// GroupCommitMaxWait optionally waits up to this duration to coalesce more
	// callers when the queue drains (default 0: zero artificial latency).
	// Wakes immediately when GroupCommitMaxBatch is reached or Close is called.
	GroupCommitMaxWait time.Duration
	// NextSeq overrides the initial sequence when bootstrapping an empty WAL
	// (default 1). Ignored when existing segments are present.
	NextSeq uint64
	// OnSegmentSealed is invoked when a segment is sealed before rotating to a
	// new segment. Safe to inspect read-only methods (LastSeq, Segments, Stats);
	// must not invoke Append/Rotate/Reset/TruncateBefore.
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

	lastSeqAtomic   atomic.Uint64
	syncCalls       atomic.Uint64
	groupCommits    atomic.Uint64
	recordsAppended atomic.Uint64

	qMu     sync.Mutex
	qCond   *sync.Cond
	queue   commitQueue
	writing bool
	closed  bool

	// viewMu protects segment names and the root during streamed Replay.
	// Destructive operations acquire viewMu before ioMu. Ordinary appends do not.
	viewMu      sync.RWMutex
	ioMu        sync.Mutex
	ioClosed    bool
	rollbackErr error // an unconfirmed rollback requires Close and recovery from disk
	segments    []SegmentMeta
	activeFile  *os.File
	activeSize  int64
	dirSynced   bool
	pathSynced  bool // durable reachability of the WAL directory itself
	lastSeq     uint64
	nextSeq     uint64
	writeBuf    []byte
}

// Open opens or initializes a WAL inside dir (must be an absolute, non-symlink
// path with mode 0700 on Unix). Existing segments are verified before returning;
// an incomplete or zero-filled trailing frame at EOF of the active tail segment
// is truncated. SyncAlways establishes the private directory chain before
// any record can be acknowledged. Keep its ancestors trusted and stable;
// the enclosing pre-existing non-private ancestor must already be durable.
func Open(dir string, opts Options) (*Log, error) {
	if opts.SyncMode != SyncAlways && opts.SyncMode != SyncNone {
		return nil, errors.New("wal: invalid sync mode")
	}
	root, resolved, err := fsx.OpenPrivateRoot(dir, fsx.PrivateRootOptions{
		Create: true,
		Owner:  fsx.OwnerCurrentUser,
	})
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = root.Close()
		}
	}()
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
	if cfg.SyncMode == SyncAlways {
		if err := l.syncOpenPath(); err != nil {
			return nil, err
		}
	}
	if err := l.recoverLocked(); err != nil {
		if l.activeFile != nil {
			_ = l.activeFile.Close()
		}
		return nil, err
	}
	l.lastSeqAtomic.Store(l.lastSeq)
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

// syncDirPath delegates to fsx.SyncDir while tolerating errors.ErrUnsupported
// on non-Unix platforms (where operators manage equivalent durability/ACLs).
func syncDirPath(dir string) error {
	if err := fsx.SyncDir(dir); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return nil
}

func (l *Log) lockIO() error {
	if l == nil {
		return ErrClosed
	}
	l.ioMu.Lock()
	if l.ioClosed || l.root == nil {
		l.ioMu.Unlock()
		return ErrClosed
	}
	if l.rollbackErr != nil {
		err := l.rollbackErr
		l.ioMu.Unlock()
		return err
	}
	return nil
}

// LastSeq returns the current visible sequence watermark (0 if empty). It
// is not a durability receipt: SyncNone skips fsync, and a failed directory
// sync may advance it even though the caller receives ErrCommitUncertain.
func (l *Log) LastSeq() uint64 {
	if l == nil {
		return 0
	}
	return l.lastSeqAtomic.Load()
}

// Segments returns a snapshot copy of all segment metadata sorted by FirstSeq.
func (l *Log) Segments() []SegmentMeta {
	if l == nil {
		return nil
	}
	l.ioMu.Lock()
	defer l.ioMu.Unlock()
	return slices.Clone(l.segments)
}

// Stats returns current disk usage, segment counters, and commit statistics.
func (l *Log) Stats() Stats {
	if l == nil {
		return Stats{}
	}
	l.ioMu.Lock()
	defer l.ioMu.Unlock()
	st := Stats{
		Segments:        len(l.segments),
		ActiveBytes:     l.activeSize,
		LastSeq:         l.lastSeq,
		SyncCalls:       l.syncCalls.Load(),
		GroupCommits:    l.groupCommits.Load(),
		RecordsAppended: l.recordsAppended.Load(),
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
	if !l.closed {
		l.closed = true
		l.qCond.Broadcast()
	}
	for l.writing {
		l.qCond.Wait()
	}
	l.qMu.Unlock()

	l.viewMu.Lock()
	defer l.viewMu.Unlock()
	l.ioMu.Lock()
	defer l.ioMu.Unlock()
	if l.ioClosed {
		return nil
	}
	l.ioClosed = true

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
	l.writeBuf = nil
	return errors.Join(errs...)
}
