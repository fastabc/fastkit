package bbolt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/syncx"
	bolt "go.etcd.io/bbolt"
)

const (
	dbFileName         = "state.bolt"
	defaultSweepPeriod = 20 * time.Millisecond
)

var (
	// ErrMissingDir is returned when Open/OpenReadOnly/HasState is given an empty or relative path.
	ErrMissingDir = errors.New("objstore/bbolt: absolute private directory required")
	// ErrUnsupportedSchema is returned when state.bolt contains an unknown schema version.
	ErrUnsupportedSchema = errors.New("objstore/bbolt: unsupported database schema")
)

// Options customizes embedded bbolt Store behavior.
type Options struct {
	// WatchBuffer caps live and replay batches per watcher (default 1024).
	// Overflow closes the stream. Rebuild with View and WatchFrom.
	WatchBuffer int
	// WatchHistory sets how many recent revision batches are retained in memory
	// for ResumeWatcher.WatchFrom replay (default 1024). Eviction and restart
	// discard history. A cursor before the retained window requires a new View.
	WatchHistory int
	// LeaseSweepInterval controls background expiry polling for TTL object
	// leases (default 20ms).
	LeaseSweepInterval time.Duration
	// NoSync disables fsync per commit; use only in tests or explicitly
	// non-durable scratch workloads. Production defaults to false.
	NoSync bool
	// Now overrides the wall clock (primarily for deterministic tests).
	Now func() time.Time
	// Owner enforces Unix UID ownership on dir and state.bolt
	// (default OwnerCurrentUser).
	Owner fsx.OwnerPolicy
}

// ReadOnlyOptions configures OpenReadOnly and HasStateWithOptions.
type ReadOnlyOptions struct {
	Owner fsx.OwnerPolicy
}

// Store implements objstore.Store, objstore.MetaLister, objstore.LeaseStore,
// and objstore.ResumeWatcher on a single-file embedded bbolt database.
type Store struct {
	db       *bolt.DB
	root     *os.Root
	lock     *fsx.Lock
	dir      string
	nowFn    func() time.Time
	hub      *watchHub
	readOnly bool

	writer      syncx.Gate
	expiry      expiryHint // serialized by writer, unknown on open
	mu          sync.RWMutex
	closed      bool
	stopSweep   chan struct{}
	sweepDone   chan struct{}
	closeOnce   sync.Once
	closeResult error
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
// directory (created with mode 0700 if absent).
func Open(dir string, opts Options) (*Store, error) {
	if opts.Owner > fsx.OwnerCurrentUserOrRoot {
		return nil, fs.ErrInvalid
	}
	cleaned, err := validateStoreDir(dir)
	if err != nil {
		return nil, err
	}
	owner := opts.Owner
	if owner == fsx.OwnerAny {
		owner = fsx.OwnerCurrentUser
	}
	root, resolved, err := fsx.OpenPrivateRoot(cleaned, fsx.PrivateRootOptions{
		Create: true,
		Owner:  owner,
	})
	if err != nil {
		return nil, fmt.Errorf("objstore/bbolt: open private root: %w", err)
	}
	lock, err := fsx.AcquireDirLockAt(root)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	db, err := bolt.Open(filepath.Join(resolved, dbFileName), 0o600, &bolt.Options{
		Timeout:      time.Second,
		FreelistType: bolt.FreelistMapType,
		NoSync:       opts.NoSync,
		OpenFile: func(_ string, flag int, mode os.FileMode) (*os.File, error) {
			return root.OpenFile(dbFileName, flag, mode)
		},
	})
	if err != nil {
		_ = lock.Release()
		_ = root.Close()
		return nil, fmt.Errorf("objstore/bbolt: open db: %w", err)
	}

	initRev, err := initSchema(db)
	if err != nil {
		_ = db.Close()
		_ = lock.Release()
		_ = root.Close()
		return nil, err
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	sweep := opts.LeaseSweepInterval
	if sweep <= 0 {
		sweep = defaultSweepPeriod
	}

	s := &Store{
		writer:    syncx.NewGate(),
		db:        db,
		root:      root,
		lock:      lock,
		dir:       resolved,
		nowFn:     nowFn,
		hub:       newWatchHub(initRev, opts.WatchHistory, opts.WatchBuffer),
		stopSweep: make(chan struct{}),
		sweepDone: make(chan struct{}),
	}
	go s.runLeaseSweeper(sweep)
	return s, nil
}

func initSchema(db *bolt.DB) (int64, error) {
	var rev int64
	err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{
			bucketMeta,
			bucketObjects,
			bucketObjMeta,
			bucketObjLeases,
			bucketObjLeaseKeys,
			bucketNamedLeases,
		} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		meta := tx.Bucket(bucketMeta)
		if ver := meta.Get(metaSchemaKey); ver == nil {
			if err := meta.Put(metaSchemaKey, currentSchemaVersion); err != nil {
				return err
			}
		} else if !bytes.Equal(ver, currentSchemaVersion) {
			return fmt.Errorf("%w: %q", ErrUnsupportedSchema, string(ver))
		}
		if raw := meta.Get(metaRevKey); raw == nil {
			if err := meta.Put(metaRevKey, encodeInt64BE(0)); err != nil {
				return err
			}
		} else {
			var err error
			rev, err = decodeInt64BE(raw)
			if err != nil {
				return err
			}
		}
		if meta.Get(metaLeaseSeq) == nil {
			if err := meta.Put(metaLeaseSeq, encodeInt64BE(0)); err != nil {
				return err
			}
		}
		return nil
	})
	return rev, err
}

// Dir returns the resolved private directory hosting state.bolt.
func (s *Store) Dir() string { return s.dir }

func (s *Store) now() time.Time { return s.nowFn().UTC() }

// Close stops background lease sweeping, closes watchers, and releases the
// database file and directory lock. Idempotent.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		if s.stopSweep != nil {
			close(s.stopSweep)
			<-s.sweepDone
		}
		if s.hub != nil {
			s.hub.close()
		}
		var errs []error
		if s.db != nil {
			errs = append(errs, s.db.Close())
		}
		if s.lock != nil {
			errs = append(errs, s.lock.Release())
		}
		if s.root != nil {
			errs = append(errs, s.root.Close())
		}
		s.closeResult = errors.Join(errs...)
	})
	return s.closeResult
}

// CompactTo writes a compacted snapshot copy of the database into destPath
// without interrupting concurrent readers. destPath must be an absolute path
// that does not equal the active state.bolt file.
func (s *Store) CompactTo(ctx context.Context, destPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cleaned := filepath.Clean(destPath)
	if !filepath.IsAbs(cleaned) || cleaned == filepath.Join(s.dir, dbFileName) {
		return errors.New("objstore/bbolt: distinct absolute destination path required")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return os.ErrClosed
	}
	dst, err := bolt.Open(cleaned, 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return fmt.Errorf("objstore/bbolt: open compact destination: %w", err)
	}
	defer func() { _ = dst.Close() }()
	if err := bolt.Compact(dst, s.db, 0); err != nil {
		return fmt.Errorf("objstore/bbolt: compact: %w", err)
	}
	return dst.Close()
}

// Watch implements objstore.Store.
func (s *Store) Watch(ctx context.Context, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return nil, os.ErrClosed
	}
	return s.hub.watch(ctx, ranges)
}

// WatchFrom implements objstore.ResumeWatcher.
func (s *Store) WatchFrom(ctx context.Context, afterRevision int64, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return nil, os.ErrClosed
	}
	return s.hub.watchFrom(ctx, afterRevision, ranges)
}

// Fenced returns a Store wrapper that atomically checks source on every write.
func (s *Store) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return fencedStore{Store: s, source: source}
}

// HasState reports whether dir already contains an initialized state.bolt file
// without creating directories or acquiring locks. A missing dir returns (false, nil).
func HasState(dir string) (bool, error) {
	return HasStateWithOptions(dir, ReadOnlyOptions{})
}

// HasStateWithOptions behaves like HasState with explicit ReadOnlyOptions.
func HasStateWithOptions(dir string, opts ReadOnlyOptions) (bool, error) {
	if opts.Owner > fsx.OwnerCurrentUserOrRoot {
		return false, fs.ErrInvalid
	}
	cleaned, err := validateStoreDir(dir)
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(cleaned); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	root, _, err := fsx.OpenPrivateRoot(cleaned, fsx.PrivateRootOptions{
		Create: false,
		Owner:  opts.Owner,
	})
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(dbFileName)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular() && info.Size() > 0, nil
}

// ReadOnlyStore exposes a read-only view of an existing state.bolt file without
// mutating disk or spawning background goroutines.
type ReadOnlyStore struct {
	objstore.Store
	inner *Store
}

var (
	_ objstore.Store         = (*ReadOnlyStore)(nil)
	_ objstore.MetaLister    = (*ReadOnlyStore)(nil)
	_ objstore.ResumeWatcher = (*ReadOnlyStore)(nil)
	_ objstore.Unwrapper     = (*ReadOnlyStore)(nil)
	_ io.Closer              = (*ReadOnlyStore)(nil)
)

func (r *ReadOnlyStore) Unwrap() objstore.Store { return r.Store }
func (r *ReadOnlyStore) Dir() string            { return r.inner.dir }
func (r *ReadOnlyStore) Close() error           { return r.inner.Close() }

func (r *ReadOnlyStore) ListMeta(ctx context.Context, rng objstore.Range) ([]objstore.ObjectMeta, error) {
	return objstore.ListMeta(ctx, r.Store, rng)
}

func (r *ReadOnlyStore) WatchFrom(ctx context.Context, afterRevision int64, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	return objstore.WatchFrom(ctx, r.Store, afterRevision, ranges...)
}

// OpenReadOnly opens an existing state.bolt file in bbolt read-only mode.
func OpenReadOnly(dir string, opts ReadOnlyOptions) (*ReadOnlyStore, error) {
	if opts.Owner > fsx.OwnerCurrentUserOrRoot {
		return nil, fs.ErrInvalid
	}
	cleaned, err := validateStoreDir(dir)
	if err != nil {
		return nil, err
	}
	root, resolved, err := fsx.OpenPrivateRoot(cleaned, fsx.PrivateRootOptions{
		Create: false,
		Owner:  opts.Owner,
	})
	if err != nil {
		return nil, fmt.Errorf("objstore/bbolt: open read-only root: %w", err)
	}
	db, err := bolt.Open(filepath.Join(resolved, dbFileName), 0o600, &bolt.Options{
		ReadOnly: true,
		Timeout:  time.Second,
		OpenFile: func(_ string, flag int, mode os.FileMode) (*os.File, error) {
			return root.OpenFile(dbFileName, flag, mode)
		},
	})
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("objstore/bbolt: open read-only db: %w", err)
	}
	var rev int64
	if err := db.View(func(tx *bolt.Tx) error {
		meta := tx.Bucket(bucketMeta)
		if meta == nil || !bytes.Equal(meta.Get(metaSchemaKey), currentSchemaVersion) {
			return ErrUnsupportedSchema
		}
		var decErr error
		rev, decErr = decodeInt64BE(meta.Get(metaRevKey))
		return decErr
	}); err != nil {
		_ = db.Close()
		_ = root.Close()
		return nil, err
	}
	inner := &Store{
		db:       db,
		root:     root,
		dir:      resolved,
		nowFn:    func() time.Time { return time.Now().UTC() },
		hub:      newWatchHub(rev, 1, 16),
		readOnly: true,
	}
	return &ReadOnlyStore{
		Store: objstore.NewReadOnly(inner),
		inner: inner,
	}, nil
}

type fencedStore struct {
	*Store
	source objstore.FenceTokenSource
}

var (
	_ objstore.Store         = fencedStore{}
	_ objstore.MetaLister    = fencedStore{}
	_ objstore.ResumeWatcher = fencedStore{}
	_ objstore.Unwrapper     = fencedStore{}
)

func (f fencedStore) Unwrap() objstore.Store { return f.Store }

func (f fencedStore) resolveToken(ctx context.Context) (objstore.FenceToken, error) {
	if f.source == nil {
		return objstore.FenceToken{}, &objstore.FenceError{}
	}
	return f.source(ctx), nil
}

func (f fencedStore) Fenced(source objstore.FenceTokenSource) objstore.Store {
	return f.Store.Fenced(source)
}
