package file

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/fastabc/fastkit/fsx"
	"github.com/fastabc/fastkit/objstore"
	"github.com/fastabc/fastkit/objstore/internal/memengine"
	"github.com/fastabc/fastkit/wal"
)

const maxReadOnlyRetries = 5

// ReadOnlyOptions configures OpenReadOnly and HasStateWithOptions.
type ReadOnlyOptions struct {
	// MaxSnapshotBytes bounds snapshot.fks size (default 128 MiB).
	MaxSnapshotBytes int64
	// Owner optionally enforces Unix UID ownership on the store directory,
	// snapshot file, and WAL segments (default OwnerAny for operator diagnostics;
	// pass fsx.OwnerCurrentUser for strict same-user enforcement).
	Owner fsx.OwnerPolicy
}

// ReadOnlyStore is an immutable point-in-time snapshot loaded from an
// objstore/file directory without acquiring an exclusive lock, creating or
// modifying files, or spawning background goroutines.
//
// All object and lease mutations fail closed with objstore.ErrReadOnly.
// objstore.LeaseStoreOf returns a read-only LeaseStore permitting GetLease.
type ReadOnlyStore struct {
	objstore.Store
	engine *memengine.Engine
	dir    string
}

var (
	_ objstore.Store              = (*ReadOnlyStore)(nil)
	_ objstore.MetaLister         = (*ReadOnlyStore)(nil)
	_ objstore.ResumeWatcher      = (*ReadOnlyStore)(nil)
	_ objstore.TransactionLimiter = (*ReadOnlyStore)(nil)
	_ objstore.Unwrapper          = (*ReadOnlyStore)(nil)
	_ io.Closer                   = (*ReadOnlyStore)(nil)
)

// Unwrap returns the inner read-only objstore.Store so IsReadOnly,
// LeaseStoreOf, SupportsResumeWatch, and MaxTransactionChanges preserve
// read-only boundaries.
func (s *ReadOnlyStore) Unwrap() objstore.Store { return s.Store }

// ListMeta implements objstore.MetaLister.
func (s *ReadOnlyStore) ListMeta(ctx context.Context, r objstore.Range) ([]objstore.ObjectMeta, error) {
	return objstore.ListMeta(ctx, s.Store, r)
}

// WatchFrom implements objstore.ResumeWatcher over the immutable snapshot.
func (s *ReadOnlyStore) WatchFrom(ctx context.Context, afterRevision int64, ranges ...objstore.Range) (<-chan objstore.RevisionBatch, error) {
	return objstore.WatchFrom(ctx, s.Store, afterRevision, ranges...)
}

// MaxTransactionChanges implements objstore.TransactionLimiter.
func (s *ReadOnlyStore) MaxTransactionChanges() int {
	return objstore.MaxTransactionChanges(s.Store)
}

// Dir returns the resolved private directory from which this snapshot was loaded.
func (s *ReadOnlyStore) Dir() string { return s.dir }

// Close releases in-memory state held by the snapshot. Idempotent.
func (s *ReadOnlyStore) Close() error {
	if s == nil || s.engine == nil {
		return nil
	}
	return s.engine.Close(nil)
}

// HasState reports whether dir already contains an initialized objstore/file
// snapshot or WAL without creating directories or acquiring locks. A missing
// directory returns (false, nil).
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
	root, resolved, err := fsx.OpenPrivateRoot(cleaned, fsx.PrivateRootOptions{
		Create: false,
		Owner:  opts.Owner,
	})
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()

	if _, err := root.Lstat(snapshotFileName); err == nil {
		return true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return wal.HasSegments(filepath.Join(resolved, walSubDirName), wal.ReadOnlyOptions{
		Owner: opts.Owner,
	})
}

// OpenReadOnly loads a coherent point-in-time snapshot from dir without taking
// an exclusive lock, mutating disk, or starting background goroutines. When a
// live writer concurrently compacts and prunes WAL segments, OpenReadOnly
// retries up to 5 times to capture a consistent snapshot+WAL pair.
func OpenReadOnly(dir string, opts ReadOnlyOptions) (*ReadOnlyStore, error) {
	if opts.Owner > fsx.OwnerCurrentUserOrRoot {
		return nil, fs.ErrInvalid
	}
	cleaned, err := validateStoreDir(dir)
	if err != nil {
		return nil, err
	}
	maxSnap := opts.MaxSnapshotBytes
	if maxSnap <= 0 {
		maxSnap = defaultMaxSnapshot
	}
	var lastErr error
	for attempt := range maxReadOnlyRetries {
		if attempt > 0 {
			runtime.Gosched()
		}
		snap, resolved, retryable, err := loadPointInTimeSnapshot(cleaned, maxSnap, opts.Owner)
		if err == nil {
			eng := memengine.New(memengine.Options{})
			eng.Load(snap, time.Now())
			return &ReadOnlyStore{
				Store:  objstore.NewReadOnly(eng),
				engine: eng,
				dir:    resolved,
			}, nil
		}
		lastErr = err
		if !retryable {
			return nil, err
		}
	}
	return nil, fmt.Errorf("objstore/file: concurrent compaction prevented consistent read-only snapshot: %w", lastErr)
}

func loadPointInTimeSnapshot(cleaned string, maxSnap int64, owner fsx.OwnerPolicy) (memengine.Snapshot, string, bool, error) {
	root, resolved, err := fsx.OpenPrivateRoot(cleaned, fsx.PrivateRootOptions{
		Create: false,
		Owner:  owner,
	})
	if err != nil {
		return memengine.Snapshot{}, "", false, err
	}
	defer func() { _ = root.Close() }()

	snap, beforeInfo, err := readSnapshotAt(root, maxSnap, owner)
	if err != nil {
		if snapshotChanged(root, beforeInfo) {
			return memengine.Snapshot{}, "", true, err
		}
		return memengine.Snapshot{}, "", false, err
	}

	walDir := filepath.Join(resolved, walSubDirName)
	replayer := memengine.NewReplayer(snap)
	res, err := wal.ReplayReadOnly(walDir, wal.ReadOnlyOptions{
		Owner:         owner,
		AllowLiveTail: true,
	}, 1, func(r wal.Record) error {
		if r.Flags != flagMutation {
			return fmt.Errorf("%w: unexpected WAL record flags %d", wal.ErrCorrupt, r.Flags)
		}
		mut, decErr := decodeMutation(r.Payload)
		if decErr != nil {
			return fmt.Errorf("%w: decode mutation seq %d: %v", wal.ErrCorrupt, r.Seq, decErr)
		}
		replayer.Apply(mut)
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		// Distinguish absent wal/ dir (clean/empty store) from a WAL segment
		// pruned mid-read by concurrent compaction.
		if _, statErr := os.Lstat(walDir); errors.Is(statErr, fs.ErrNotExist) {
			if snapshotChanged(root, beforeInfo) {
				return memengine.Snapshot{}, "", true, err
			}
			return snap, resolved, false, nil
		}
		return memengine.Snapshot{}, "", true, err
	}
	if err != nil {
		if snapshotChanged(root, beforeInfo) {
			return memengine.Snapshot{}, "", true, err
		}
		return memengine.Snapshot{}, "", false, err
	}

	expectedNext := uint64(max(int64(0), snap.LogSeq)) + 1
	if res.Segments > 0 && res.FirstSeq > expectedNext {
		if snapshotChanged(root, beforeInfo) {
			return memengine.Snapshot{}, "", true, fmt.Errorf("wal advanced past snapshot seq %d (first=%d)", snap.LogSeq, res.FirstSeq)
		}
		return memengine.Snapshot{}, "", false, fmt.Errorf("%w: wal sequence gap (snapshot logSeq=%d, wal firstSeq=%d)", ErrCorruptSnapshot, snap.LogSeq, res.FirstSeq)
	}
	if replayer.Applied() > 0 {
		snap = replayer.Build()
	}
	return snap, resolved, false, nil
}

func snapshotChanged(root *os.Root, before os.FileInfo) bool {
	after, err := root.Lstat(snapshotFileName)
	if errors.Is(err, fs.ErrNotExist) {
		return before != nil
	}
	if err != nil {
		return false
	}
	if before == nil {
		return true
	}
	return !os.SameFile(before, after) || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime())
}
