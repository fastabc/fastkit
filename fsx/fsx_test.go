package fsx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fastabc/fastkit/iox"
)

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "sub", "data.txt")
	if err := WriteFileAtomic(dst, []byte("hello"), 0o600); err != nil {
		t.Fatalf("WriteFileAtomic: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "hello" {
		t.Fatalf("got %q, want %q", got, "hello")
	}
}

func TestAcquireLock(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "state.lock")
	l1, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock 1: %v", err)
	}
	if _, err := AcquireLock(lockPath); !errors.Is(err, ErrLocked) {
		t.Fatalf("AcquireLock 2 err = %v, want ErrLocked", err)
	}
	if err := l1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock 3 after release: %v", err)
	}
	_ = l2.Release()
}

func TestRootsCheck(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	roots, err := NewRoots([]string{root})
	if err != nil {
		t.Fatalf("NewRoots: %v", err)
	}
	inside := filepath.Join(root, "nested", "file.json")
	if _, err := roots.Check(inside); err != nil {
		t.Fatalf("Check inside: %v", err)
	}
	if _, err := roots.Check(filepath.Join(outside, "secret.txt")); err == nil {
		t.Fatal("expected error for path outside root")
	}
	link := filepath.Join(root, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := roots.Check(filepath.Join(link, "secret.txt")); err == nil {
		t.Fatal("expected error for symlink escape")
	}
}

// ReadFile preserves the configured roots' bounds without imposing a new
// access-mode policy. A legitimate symlink under the root may name data.
func TestRootsReadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data")
	if err := os.WriteFile(path, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	roots, err := NewRoots([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		max int64
		err error
	}{{3, nil}, {2, iox.ErrLimitExceeded}, {-1, iox.ErrInvalidLimit}} {
		got, err := roots.ReadFile(path, tc.max)
		if !errors.Is(err, tc.err) || (err == nil && string(got) != "abc") {
			t.Fatalf("max=%d: got %q, %v", tc.max, got, err)
		}
	}
	if _, err := roots.ReadFile(dir, 32); err == nil {
		t.Fatal("directory is not a file")
	}
	t.Run("in-root link", func(t *testing.T) {
		alias := filepath.Join(dir, "current")
		if err := os.Symlink("data", alias); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if got, err := roots.ReadFile(alias, 3); err != nil || string(got) != "abc" {
			t.Fatalf("linked read got %q, %v", got, err)
		}
	})
}

func TestWriteFileAtomicWithOptionsAndStage(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "state.json")
	res, err := WriteFileAtomicWithOptions(dst, []byte(`{"v":1}`), WriteOptions{
		Perm:     0o600,
		SyncFile: true,
		SyncDir:  true,
	})
	if !res.Renamed || !errors.Is(err, wantSyncDirErr) {
		t.Fatalf("WriteFileAtomicWithOptions = (%+v, %v)", res, err)
	}
	staged, err := StageFileAtomic(dst, []byte(`{"v":2}`), WriteOptions{Perm: 0o600, SyncFile: true})
	if err != nil {
		t.Fatalf("StageFileAtomic: %v", err)
	}
	tmpPath := staged.TempPath()
	if _, err := os.Stat(tmpPath); err != nil {
		t.Fatalf("staged temp missing: %v", err)
	}
	// Discarding before Commit must leave original intact and delete temp file.
	staged.Discard()
	if _, err := os.Stat(tmpPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file not cleaned: %v", err)
	}
	got, _ := os.ReadFile(dst)
	if string(got) != `{"v":1}` {
		t.Fatalf("destination mutated on discard: %q", got)
	}
}

func TestAcquireDirLockAndContext(t *testing.T) {
	dir := t.TempDir()
	dl, err := AcquireDirLock(dir)
	if err != nil {
		t.Fatalf("AcquireDirLock 1: %v", err)
	}
	if _, err := AcquireDirLock(dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("AcquireDirLock 2 = %v, want ErrLocked", err)
	}
	_ = dl.Release()

	// The directory lock must not silently lock a regular file inode.
	ordinary := filepath.Join(dir, "ordinary")
	if err := os.WriteFile(ordinary, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if lock, err := AcquireDirLock(ordinary); err == nil {
		_ = lock.Release()
		t.Fatal("AcquireDirLock accepted a regular file")
	}
	// Cancellation before admission must not create a lock file or hold it.
	lockPath := filepath.Join(dir, "ctx.lock")
	canceled, stop := context.WithCancel(context.Background())
	stop()
	if lock, err := AcquireLockContext(canceled, lockPath, 0); lock != nil || !errors.Is(err, context.Canceled) {
		_ = lock.Release()
		t.Fatalf("pre-canceled lock admission = (%v, %v)", lock, err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled call created a lock file: %v", err)
	}
	l1, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if _, err := AcquireLockContext(ctx, lockPath, 10*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AcquireLockContext timeout = %v, want DeadlineExceeded", err)
	}
	go func() {
		time.Sleep(25 * time.Millisecond)
		_ = l1.Release()
	}()
	l2, err := AcquireLockContext(context.Background(), lockPath, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("AcquireLockContext retry: %v", err)
	}
	_ = l2.Release()
}

func TestOpenRootAndReadFileWithin(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("12345"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "ext.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	roots, err := NewRoots([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	r, err := roots.OpenRoot(root)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	_ = r.Close()
	if _, err := roots.OpenRoot(outside); err == nil {
		t.Fatal("expected OpenRoot outside rejection")
	}
	got, err := ReadFileWithin(root, "ok.txt", 5)
	if err != nil || string(got) != "12345" {
		t.Fatalf("ReadFileWithin = (%q, %v)", got, err)
	}
	if _, err := ReadFileWithin(root, "ok.txt", 4); !errors.Is(err, iox.ErrLimitExceeded) {
		t.Fatalf("ReadFileWithin limit = %v, want ErrLimitExceeded", err)
	}
	if _, err := ReadFileWithin(root, ".", 16); err == nil {
		t.Fatal("expected directory rejection")
	}
}

func TestOpenRootRejectsReplacedRoot(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "allowed")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	roots, err := NewRoots([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, filepath.Join(parent, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if r, err := roots.OpenRoot(filepath.Join(dir, "nested")); err == nil {
		_ = r.Close()
		t.Fatal("new directory reused trusted name")
	}
}

func TestOpenRootDescendant(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	roots, err := NewRoots([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nested", filepath.Join(dir, "alias")); err != nil {
		t.Skip(err)
	}
	r, err := roots.OpenRoot(filepath.Join(dir, "alias"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if _, err := r.Open(".."); err == nil {
		t.Fatal("opened parent")
	}
}

func TestOpenPrivateRootSyncDirAndWriteResultDurable(t *testing.T) {
	base := t.TempDir()
	priv := filepath.Join(base, "private")
	root, resolved, err := OpenPrivateRoot(priv, PrivateRootOptions{Create: true})
	if err != nil {
		t.Fatalf("OpenPrivateRoot: %v", err)
	}
	defer func() { _ = root.Close() }()
	if resolved == "" {
		t.Fatal("empty resolved path")
	}
	if err := SyncDir(resolved); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SyncDir: %v", err)
	}
	if err := SyncRootDir(root); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("SyncRootDir: %v", err)
	}

	dst := filepath.Join(resolved, "durable.txt")
	res, err := WriteFileAtomicWithOptions(dst, []byte("ok"), WriteOptions{
		Perm:     0o600,
		SyncFile: true,
		SyncDir:  true,
	})
	if !errors.Is(err, wantSyncDirErr) {
		t.Fatalf("WriteFileAtomicWithOptions err = %v", err)
	}
	if wantSyncDirErr == nil && !res.Durable {
		t.Fatalf("expected WriteResult.Durable=true when SyncFile+SyncDir succeed: %+v", res)
	}
	resNoSync, err := WriteFileAtomicWithOptions(dst, []byte("ok2"), WriteOptions{Perm: 0o600})
	if err != nil || resNoSync.Durable {
		t.Fatalf("expected Durable=false without sync: (%+v, %v)", resNoSync, err)
	}
}
