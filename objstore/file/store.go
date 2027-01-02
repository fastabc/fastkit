package file

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
	"github.com/fastabc/fastkit/wal"
)

const (
	snapshotFileName     = "snapshot.fks"
	walSubDirName        = "wal"
	flagMutation         = uint16(1)
	defaultCompactOps    = 256
	defaultCompactBytes  = 1 << 20 // 1 MiB
	defaultWatchBuffer   = 1024
	defaultWALSegMaxSize = 16 << 20  // 16 MiB
	defaultMaxSnapshot   = 128 << 20 // 128 MiB
)

var (
	// ErrMissingDir is returned when Open/OpenReadOnly/HasState is called with an empty or relative path.
	ErrMissingDir = errors.New("objstore/file: absolute private directory required")
	// ErrCorruptSnapshot is returned when snapshot.fks is empty, oversized, or unreadable.
	ErrCorruptSnapshot = errors.New("objstore/file: corrupt snapshot")
)

// Options customizes durable Snapshot + WAL behavior for Open. CompactOps
// and CompactBytes schedule checkpoints and do not impose hard size limits.
type Options struct {
	// CompactOps triggers a background snapshot checkpoint after this many WAL
	// frames (default 256).
	CompactOps int
	// CompactBytes triggers a background snapshot checkpoint after this many
	// WAL payload bytes (default 1 MiB).
	CompactBytes int64
	// WALSegmentMaxBytes bounds individual WAL segment size (default 16 MiB).
	WALSegmentMaxBytes int64
	// MaxSnapshotBytes bounds snapshot.fks size on read and checkpoint (default
	// 128 MiB). A checkpoint over the limit retains the prior snapshot and WAL.
	MaxSnapshotBytes int64
	// WatchBuffer sets live capacity in revision batches (default 1024).
	// Replay may expand it to fit retained matches. Slow readers must resync.
	WatchBuffer int
	// WatchHistory sets how many recent revision batches are retained in memory
	// for ResumeWatcher.WatchFrom replay (default 1024).
	WatchHistory int
	// Warn optionally logs asynchronous lease-expiry or compaction interruptions.
	Warn func(msg string, err error)

	// Optional durability hooks for fault-injection testing.
	SyncFile func(*os.File) error
	SyncDir  func(string) error
}

// Store persists objects and leases in a private 0700 directory using an atomic
// snapshot checkpoint paired with an incremental fastkit/wal delta log.
type Store struct {
	*memengine.Engine
	pipeline         *writePipeline
	dir              string
	root             *os.Root
	lock             *fsx.Lock
	log              *wal.Log
	compactOps       int64
	compactBytes     int64
	maxSnapshotBytes int64
	warn             func(string, error)
	syncFile         func(*os.File) error
	syncDir          func(string) error

	walOps       atomic.Int64
	walBytes     atomic.Int64
	walUncertain atomic.Bool

	compactMu        sync.Mutex
	compactCh        chan struct{}
	stopCompact      chan struct{}
	compactDone      chan struct{}
	stopOnce         sync.Once
	recoveryRequired bool // protected by commitMu; only a fresh Open recovers
	closed           bool
}

var (
	_ objstore.Store         = (*Store)(nil)
	_ objstore.MetaLister    = (*Store)(nil)
	_ objstore.LeaseStore    = (*Store)(nil)
	_ objstore.ResumeWatcher = (*Store)(nil)
)

func validateStoreDir(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", ErrMissingDir
	}
	cleaned := filepath.Clean(dir)
	if cleaned == filepath.Dir(cleaned) {
		return "", ErrMissingDir
	}
	return cleaned, nil
}

// Open exclusively owns dir until Close. dir must be an absolute non-symlink
// directory (created with mode 0700 if absent). Pass Options{} for defaults.
func Open(dir string, opts Options) (*Store, error) {
	cleaned, err := validateStoreDir(dir)
	if err != nil {
		return nil, err
	}
	root, resolved, err := fsx.OpenPrivateRoot(cleaned, fsx.PrivateRootOptions{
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
	s := &Store{
		dir:              resolved,
		root:             root,
		lock:             lock,
		compactOps:       int64(cfg.CompactOps),
		compactBytes:     cfg.CompactBytes,
		maxSnapshotBytes: cfg.MaxSnapshotBytes,
		warn:             cfg.Warn,
		syncFile:         cfg.SyncFile,
		syncDir:          cfg.SyncDir,
		compactCh:        make(chan struct{}, 1),
		stopCompact:      make(chan struct{}),
		compactDone:      make(chan struct{}),
	}
	s.pipeline = newWritePipeline(s)
	s.Engine = memengine.New(memengine.Options{
		Persist:         s.persistLocked,
		BeforeWriteLock: s.pipeline.lockCommit,
		Warn:            cfg.Warn,
		WatchBuffer:     cfg.WatchBuffer,
		WatchHistory:    cfg.WatchHistory,
	})

	s.cleanStaleTempFilesLocked()
	snap, err := s.loadSnapshotLocked()
	if err != nil {
		return nil, err
	}
	wlog, err := wal.Open(filepath.Join(resolved, walSubDirName), wal.Options{
		SegmentMaxBytes: cfg.WALSegmentMaxBytes,
		NextSeq:         uint64(max(int64(0), snap.LogSeq)) + 1,
		SyncFile:        cfg.SyncFile,
		SyncDir:         cfg.SyncDir,
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if !keep {
			_ = wlog.Close()
		}
	}()
	s.log = wlog

	replayer := memengine.NewReplayer(snap)
	var replayedOps, replayedBytes int64
	if err := wlog.Replay(1, func(r wal.Record) error {
		if r.Flags != flagMutation {
			return fmt.Errorf("%w: unexpected WAL record flags %d", wal.ErrCorrupt, r.Flags)
		}
		mut, err := decodeMutation(r.Payload)
		if err != nil {
			return fmt.Errorf("%w: decode mutation seq %d: %v", wal.ErrCorrupt, r.Seq, err)
		}
		if replayer.Apply(mut) {
			replayedOps++
			replayedBytes += int64(len(r.Payload))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if replayer.Applied() > 0 {
		snap = replayer.Build()
	}
	s.walOps.Store(replayedOps)
	s.walBytes.Store(replayedBytes)
	s.Load(snap, time.Now())
	go s.compactLoop()
	keep = true
	return s, nil
}

func normalizeOptions(cfg Options) Options {
	if cfg.CompactOps <= 0 {
		cfg.CompactOps = defaultCompactOps
	}
	if cfg.CompactBytes <= 0 {
		cfg.CompactBytes = defaultCompactBytes
	}
	if cfg.WALSegmentMaxBytes <= 0 {
		cfg.WALSegmentMaxBytes = defaultWALSegMaxSize
	}
	if cfg.MaxSnapshotBytes <= 0 {
		cfg.MaxSnapshotBytes = defaultMaxSnapshot
	}
	if cfg.WatchBuffer <= 0 {
		cfg.WatchBuffer = defaultWatchBuffer
	}
	if cfg.Warn == nil {
		cfg.Warn = func(msg string, err error) {
			slog.Warn("objstore/file: "+msg, "error", err)
		}
	}
	if cfg.SyncFile == nil {
		cfg.SyncFile = (*os.File).Sync
	}
	if cfg.SyncDir == nil {
		cfg.SyncDir = syncDirPath
	}
	return cfg
}

func syncDirPath(dir string) error {
	if err := fsx.SyncDir(dir); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	return nil
}

// Dir returns the resolved private directory owned by this Store.
func (s *Store) Dir() string { return s.dir }

// Compact writes a durable atomic snapshot checkpoint and reclaims covered WAL
// segments without holding Engine's write lock across disk I/O.
func (s *Store) Compact() error {
	if s == nil {
		return os.ErrClosed
	}
	return s.compactBackground()
}

// Close stops background compaction, checkpoints pending healthy WAL entries,
// closes the WAL and root, and releases the exclusive directory lock. Idempotent.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.stopOnce.Do(func() { close(s.stopCompact) })
	<-s.compactDone
	s.pipeline.closeAndDrain()

	s.compactMu.Lock()
	defer s.compactMu.Unlock()
	s.pipeline.commitMu.Lock()
	defer s.pipeline.commitMu.Unlock()

	return s.Engine.Close(func(snap memengine.Snapshot) error {
		s.closed = true
		var errs []error
		if s.walOps.Load() > 0 && !s.walUncertain.Load() && !s.recoveryRequired && s.log != nil && s.root != nil {
			if err := s.writeSnapshotAtomic(snap); err != nil {
				errs = append(errs, err)
			} else {
				nextSeq := max(uint64(max(int64(0), snap.LogSeq))+1, s.log.LastSeq()+1)
				if err := s.log.Reset(nextSeq); err != nil {
					errs = append(errs, err)
				} else {
					s.walOps.Store(0)
					s.walBytes.Store(0)
				}
			}
		}
		if s.log != nil {
			if err := s.log.Close(); err != nil {
				errs = append(errs, err)
			}
			s.log = nil
		}
		if s.root != nil {
			if err := s.root.Close(); err != nil {
				errs = append(errs, err)
			}
			s.root = nil
		}
		if s.lock != nil {
			if err := s.lock.Release(); err != nil {
				errs = append(errs, err)
			}
			s.lock = nil
		}
		return errors.Join(errs...)
	})
}

func (s *Store) cleanStaleTempFilesLocked() {
	d, err := s.root.Open(".")
	if err != nil {
		return
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return
	}
	prefix := "." + snapshotFileName + ".tmp-"
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type().IsRegular() && strings.HasPrefix(name, prefix) {
			_ = s.root.Remove(name)
		}
	}
}

func (s *Store) loadSnapshotLocked() (memengine.Snapshot, error) {
	snap, _, err := readSnapshotAt(s.root, s.maxSnapshotBytes, fsx.OwnerCurrentUser)
	return snap, err
}

func readSnapshotAt(root *os.Root, maxBytes int64, owner fsx.OwnerPolicy) (memengine.Snapshot, os.FileInfo, error) {
	info, statErr := root.Lstat(snapshotFileName)
	if errors.Is(statErr, fs.ErrNotExist) {
		return memengine.Snapshot{}, nil, nil
	}
	if statErr != nil {
		return memengine.Snapshot{}, nil, fmt.Errorf("%w: %v", ErrCorruptSnapshot, statErr)
	}
	raw, err := fsx.ReadRegularAt(root, snapshotFileName, fsx.ReadPolicy{
		MaxBytes:        maxBytes,
		Permissions:     fsx.OwnerOnly,
		Owner:           owner,
		RequireNonEmpty: true,
	})
	if errors.Is(err, fs.ErrNotExist) {
		return memengine.Snapshot{}, nil, nil
	}
	if err != nil {
		return memengine.Snapshot{}, nil, fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
	}
	snap, err := decodeSnapshot(raw)
	if err != nil {
		return memengine.Snapshot{}, nil, fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
	}
	return snap, info, nil
}

func (s *Store) persistLocked(mut memengine.Mutation, _ func() memengine.Snapshot) error {
	payload, err := encodeMutation(mut)
	if err != nil {
		return err
	}
	if seq, err := s.log.Append(context.Background(), payload, flagMutation, 1); err != nil {
		if errors.Is(err, wal.ErrCommitUncertain) {
			if seq == 0 {
				s.haltForRecoveryLocked()
			}
			s.walUncertain.Store(true)
			return errors.Join(objstore.ErrCommitUncertain, err)
		}
		return err
	}
	s.walUncertain.Store(false)
	ops := s.walOps.Add(1)
	bytes := s.walBytes.Add(int64(len(payload)))
	if ops >= s.compactOps || bytes >= s.compactBytes {
		s.triggerBackgroundCompact()
	}
	return nil
}

// Caller holds both the commit and engine locks. Only disk recovery can decide
// the result when the WAL could neither commit nor confirm rollback.
func (s *Store) haltForRecoveryLocked() {
	s.recoveryRequired = true
	memengine.HaltLocked(s.Engine)
}
