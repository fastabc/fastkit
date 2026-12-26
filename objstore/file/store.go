package file

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
	"github.com/fastabc/fastkit/wal"
)

const (
	snapshotFileName     = "snapshot.json"
	walSubDirName        = "wal"
	flagMutation         = uint16(1)
	defaultCompactOps    = 256
	defaultCompactBytes  = 1 << 20 // 1 MiB
	defaultWatchBuffer   = 1024
	defaultWALSegMaxSize = 16 << 20
)

var (
	// ErrMissingDir is returned when Open is called with an empty or relative path.
	ErrMissingDir = errors.New("objstore/file: absolute private directory required")
	// ErrCorruptSnapshot is returned when snapshot.json is empty or unreadable.
	ErrCorruptSnapshot = errors.New("objstore/file: corrupt snapshot")
)

// Options customizes durable Snapshot + WAL behavior for Open.
type Options struct {
	// CompactOps triggers a full snapshot checkpoint after this many WAL frames
	// (default 256).
	CompactOps int
	// CompactBytes triggers a full snapshot checkpoint after this many WAL
	// payload bytes (default 1 MiB).
	CompactBytes int64
	// WALSegmentMaxBytes bounds individual WAL segment size (default 16 MiB).
	WALSegmentMaxBytes int64
	// WatchBuffer sets per-watcher channel capacity (default 1024).
	WatchBuffer int
	// Warn optionally logs asynchronous lease-expiry interruptions.
	Warn func(msg string, err error)

	// Optional durability hooks for fault-injection testing.
	SyncFile func(*os.File) error
	SyncDir  func(string) error
}

// Store persists objects and leases in a private 0700 directory using an atomic
// snapshot.json checkpoint paired with an incremental fastkit/wal delta log.
type Store struct {
	*memengine.Engine
	dir          string
	root         *os.Root
	lock         *fsx.Lock
	log          *wal.Log
	compactOps   int
	compactBytes int64
	walOps       int
	walBytes     int64
	walUncertain bool
	syncFile     func(*os.File) error
	syncDir      func(string) error
}

var (
	_ objstore.Store         = (*Store)(nil)
	_ objstore.MetaLister    = (*Store)(nil)
	_ objstore.LeaseStore    = (*Store)(nil)
	_ objstore.ResumeWatcher = (*Store)(nil)
)

// Open exclusively owns dir until Close. dir must be an absolute non-symlink
// directory (created with mode 0700 if absent).
func Open(dir string, opts ...Options) (*Store, error) {
	if !filepath.IsAbs(dir) {
		return nil, ErrMissingDir
	}
	cleaned := filepath.Clean(dir)
	if cleaned == filepath.Dir(cleaned) {
		return nil, ErrMissingDir
	}
	if err := os.MkdirAll(cleaned, 0o700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(cleaned)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeSymlink != 0 || !privateDirModeOK(st.Mode()) {
		return nil, errors.New("objstore/file: directory must not be a symlink and must have mode 0700")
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
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(st, opened) || !privateDirModeOK(opened.Mode()) {
		return nil, errors.New("objstore/file: directory changed during open")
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

	var cfg Options
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.CompactOps <= 0 {
		cfg.CompactOps = defaultCompactOps
	}
	if cfg.CompactBytes <= 0 {
		cfg.CompactBytes = defaultCompactBytes
	}
	if cfg.WALSegmentMaxBytes <= 0 {
		cfg.WALSegmentMaxBytes = defaultWALSegMaxSize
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

	s := &Store{
		dir:          resolved,
		root:         root,
		lock:         lock,
		compactOps:   cfg.CompactOps,
		compactBytes: cfg.CompactBytes,
		syncFile:     cfg.SyncFile,
		syncDir:      cfg.SyncDir,
	}
	s.Engine = memengine.New(memengine.Options{
		Persist:     s.persistLocked,
		Warn:        cfg.Warn,
		WatchBuffer: cfg.WatchBuffer,
	})

	s.cleanStaleTempFilesLocked()
	snap, err := s.loadSnapshotLocked()
	if err != nil {
		return nil, err
	}
	wlog, err := wal.Open(filepath.Join(resolved, walSubDirName), wal.Options{
		SegmentMaxBytes: cfg.WALSegmentMaxBytes,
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

	var mutations []memengine.Mutation
	if err := wlog.Replay(1, func(r wal.Record) error {
		if r.Flags != flagMutation {
			return fmt.Errorf("%w: unexpected WAL record flags %d", wal.ErrCorrupt, r.Flags)
		}
		var mut memengine.Mutation
		if err := json.Unmarshal(r.Payload, &mut); err != nil {
			return fmt.Errorf("%w: decode mutation seq %d: %v", wal.ErrCorrupt, r.Seq, err)
		}
		mutations = append(mutations, mut)
		s.walOps++
		s.walBytes += int64(len(r.Payload))
		return nil
	}); err != nil {
		return nil, err
	}
	if len(mutations) > 0 {
		snap = memengine.ApplyMutations(snap, mutations)
	}
	s.Engine.Load(snap, time.Now())
	keep = true
	return s, nil
}

// Dir returns the resolved private directory owned by this Store.
func (s *Store) Dir() string { return s.dir }

// Compact rewrites snapshot.json atomically and resets the WAL.
func (s *Store) Compact() error {
	s.Engine.Lock()
	defer s.Engine.Unlock()
	return s.compactLocked(s.Engine.SnapshotLocked())
}

// Close compacts pending WAL entries when healthy, closes the WAL and root,
// and releases the exclusive directory lock. Idempotent.
func (s *Store) Close() error {
	return s.Engine.Close(func(snap memengine.Snapshot) error {
		var errs []error
		if s.walOps > 0 && !s.walUncertain {
			if err := s.compactLocked(snap); err != nil {
				errs = append(errs, err)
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
	info, err := s.root.Lstat(snapshotFileName)
	if errors.Is(err, fs.ErrNotExist) {
		return memengine.Snapshot{}, nil
	}
	if err != nil {
		return memengine.Snapshot{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !privateFileModeOK(info.Mode()) {
		return memengine.Snapshot{}, fmt.Errorf("%w: unsafe snapshot file", ErrCorruptSnapshot)
	}
	if info.Size() == 0 {
		return memengine.Snapshot{}, fmt.Errorf("%w: empty snapshot file", ErrCorruptSnapshot)
	}
	raw, err := s.root.ReadFile(snapshotFileName)
	if err != nil {
		return memengine.Snapshot{}, err
	}
	var snap memengine.Snapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return memengine.Snapshot{}, fmt.Errorf("%w: %v", ErrCorruptSnapshot, err)
	}
	return snap, nil
}

func (s *Store) persistLocked(mut memengine.Mutation, snapshot func() memengine.Snapshot) error {
	if s.walOps >= s.compactOps || s.walBytes >= s.compactBytes {
		return s.compactLocked(snapshot())
	}
	payload, err := json.Marshal(mut)
	if err != nil {
		return err
	}
	if _, err := s.log.Append(context.Background(), payload, flagMutation, 1); err != nil {
		if errors.Is(err, wal.ErrCommitUncertain) {
			s.walUncertain = true
			return errors.Join(objstore.ErrCommitUncertain, err)
		}
		return err
	}
	s.walOps++
	s.walBytes += int64(len(payload))
	return nil
}

func (s *Store) compactLocked(next memengine.Snapshot) error {
	tmp, err := os.CreateTemp(s.dir, "."+snapshotFileName+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanupTmp := func() { _ = os.Remove(tmpName) }

	enc := json.NewEncoder(tmp)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(next); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return err
	}
	if err := s.syncFile(tmp); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(s.dir, snapshotFileName)); err != nil {
		cleanupTmp()
		return err
	}
	if err := s.syncDir(s.dir); err != nil {
		s.walUncertain = true
		return errors.Join(objstore.ErrCommitUncertain, err)
	}
	nextSeq := max(uint64(next.LogSeq)+1, s.log.LastSeq()+1)
	if err := s.log.Reset(nextSeq); err != nil {
		if errors.Is(err, wal.ErrCommitUncertain) {
			s.walUncertain = true
			return errors.Join(objstore.ErrCommitUncertain, err)
		}
		return err
	}
	s.walOps = 0
	s.walBytes = 0
	s.walUncertain = false
	return nil
}
