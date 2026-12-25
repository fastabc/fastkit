package fsx

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"
)

// ErrLocked is returned when an exclusive file lock is already held by another
// owner.
var ErrLocked = errors.New("fsx: file lock already held by another owner")

// Lock represents an exclusive, process-owned lock backed by a stable file or
// directory inode.
type Lock struct {
	file *os.File
	once sync.Once
	err  error
}

// AcquireLock acquires a non-blocking exclusive lock on path until Release or
// process exit. Callers must supply a trusted path and must not unlink the
// lock file while in use. This path-based API is not a symlink/ACL check.
func AcquireLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Lock{file: f}, nil
}

// AcquireDirLock acquires a non-blocking exclusive lock on dir. On Unix it
// locks the directory inode directly (matching fastgate/userregistry); on
// Windows, where LockFileEx cannot lock directory handles, it locks a stable
// ".lock" file inside dir that is never unlinked.
func AcquireDirLock(dir string) (*Lock, error) {
	f, err := openDirLockFile(dir)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Lock{file: f}, nil
}

// AcquireDirLockAt acquires the same exclusive directory lock as
// AcquireDirLock, relative to a pinned root rather than a replaceable path.
// The caller must own a trusted directory and avoid removing lock files.
func AcquireDirLockAt(root *os.Root) (*Lock, error) {
	if root == nil {
		return nil, os.ErrInvalid
	}
	dir, err := openDirectoryAt(root, ".", false, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	f, err := openRootDirLockFile(dir)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f); err != nil {
		_ = f.Close()
		return nil, err
	}
	return &Lock{file: f}, nil
}

// AcquireLockContext retries AcquireLock until acquired or ctx is canceled.
// When poll <= 0, a 25ms retry interval is used.
func AcquireLockContext(ctx context.Context, path string, poll time.Duration) (*Lock, error) {
	if poll <= 0 {
		poll = 25 * time.Millisecond
	}
	for {
		// Do not start an attempt for an already canceled caller. Cancellation
		// racing with the open may leave the stable lock file on disk, but it
		// must not leave a held lock when observed before returning.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lock, err := AcquireLock(path)
		if err == nil {
			if cancelErr := ctx.Err(); cancelErr != nil {
				if releaseErr := lock.Release(); releaseErr != nil {
					return nil, errors.Join(cancelErr, releaseErr)
				}
				return nil, cancelErr
			}
			return lock, nil
		}
		if !errors.Is(err, ErrLocked) {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// Release releases the file lock. It is idempotent and safe on a nil receiver.
func (l *Lock) Release() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() {
		unlockErr := unlockFile(l.file)
		closeErr := l.file.Close()
		if unlockErr != nil {
			l.err = unlockErr
		} else {
			l.err = closeErr
		}
	})
	return l.err
}
