//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package fsx

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestStageAndPromoteGeneration(t *testing.T) {
	dir := t.TempDir()
	root := openTestRoot(t, dir)
	lock, err := AcquireDirLockAt(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	if other, err := AcquireDirLock(dir); !errors.Is(err, ErrLocked) {
		_ = other.Release()
		t.Fatalf("path and root locks differ: %v", err)
	}
	if err := root.Mkdir("versions", 0o700); err != nil {
		t.Fatal(err)
	}
	files := []StagedFileSpec{
		{Name: "public", Data: []byte("one"), Perm: 0o644},
		{Name: "private", Data: []byte("secret"), Perm: 0o600},
	}
	one, two := filepath.Join("versions", "v1"), filepath.Join("versions", "v2")
	if err := StageDir(root, one, files); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Lstat("current"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("stage flipped current")
	}
	if err := StageDir(root, one, files); err != nil {
		t.Fatalf("idempotent stage %v", err)
	}
	if b, err := root.ReadFile(filepath.Join(one, "private")); err != nil || string(b) != "secret" {
		t.Fatalf("stage content %q %v", b, err)
	}
	info, err := root.Stat(filepath.Join(one, "private"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("private permissions %v %v", info, err)
	}
	if res, err := PromoteLink(root, "current", one, ""); err != nil || !res.Renamed || !res.Durable {
		t.Fatalf("promotion (%+v,%v)", res, err)
	}
	if res, err := PromoteLink(root, "current", one, one); err != nil || res.Renamed || !res.Durable {
		t.Fatalf("no-op promotion (%+v,%v)", res, err)
	}
	changed := []StagedFileSpec{{Name: "public", Data: []byte("two"), Perm: 0o644}, {Name: "private", Data: []byte("secret"), Perm: 0o600}}
	if err := StageDir(root, one, changed); !errors.Is(err, ErrLinkConflict) {
		t.Fatalf("immutable rewrite accepted: %v", err)
	}
	if err := StageDir(root, two, changed); err != nil {
		t.Fatal(err)
	}
	if res, err := PromoteLink(root, "current", two, ""); res.Renamed || !errors.Is(err, ErrLinkConflict) {
		t.Fatalf("stale expected promotion (%+v,%v)", res, err)
	}
	if got, err := root.Readlink("current"); err != nil || got != one {
		t.Fatalf("stale changed active: %q %v", got, err)
	}
	injected := errors.New("synthetic directory sync failure")
	if res, err := promoteLink(root, "current", two, one, func(*os.Root) error { return injected }); !errors.Is(err, injected) || !res.Renamed || res.Durable {
		t.Fatalf("uncertain durable commit (%+v,%v)", res, err)
	}
	if got, err := root.Readlink("current"); err != nil || got != two {
		t.Fatalf("rename result lost: %q %v", got, err)
	}
	if res, err := PromoteLink(root, "current", two, two); err != nil || res.Renamed || !res.Durable {
		t.Fatalf("reconcile promotion (%+v,%v)", res, err)
	}
	if b, err := root.ReadFile(filepath.Join(one, "public")); err != nil || string(b) != "one" {
		t.Fatalf("old generation lost %q %v", b, err)
	}
	if err := root.WriteFile(filepath.Join(one, "extra"), []byte("unexpected"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := StageDir(root, one, files); !errors.Is(err, ErrLinkConflict) {
		t.Fatalf("accepted extra files %v", err)
	}
}

func TestStagePromoteRejectsUnexpectedPaths(t *testing.T) {
	base, outside := t.TempDir(), t.TempDir()
	root := openTestRoot(t, base)
	if err := root.Mkdir("versions", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := root.Mkdir("known", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink(outside, "escape"); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink("known", "alias"); err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile("notlink", []byte("retain"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := []StagedFileSpec{{Name: "value", Data: []byte("ok"), Perm: 0o600}}
	for _, path := range []string{"", ".", "../absent", filepath.Join(outside, "absent"), filepath.Join("escape", "absent"), filepath.Join("alias", "absent")} {
		if err := StageDir(root, path, files); err == nil {
			t.Fatalf("unsafe stage %q accepted", path)
		}
	}
	for _, invalid := range [][]StagedFileSpec{
		{{Name: "../outside", Data: []byte("x"), Perm: 0o600}},
		{{Name: "dup", Perm: 0o600}, {Name: "dup", Perm: 0o600}},
		{{Name: "world", Perm: 0o666}},
	} {
		if err := StageDir(root, filepath.Join("versions", "new"), invalid); err == nil {
			t.Fatal("invalid files staged")
		}
	}
	for _, target := range []string{"alias", "escape", "../absent", "missing", outside} {
		if res, err := PromoteLink(root, "current", target, ""); err == nil || res.Renamed {
			t.Fatalf("unsafe promote %q (%+v,%v)", target, res, err)
		}
	}
	if res, err := PromoteLink(root, "notlink", "known", ""); !errors.Is(err, ErrLinkConflict) || res.Renamed {
		t.Fatalf("regular file replaced (%+v,%v)", res, err)
	}
	if b, err := root.ReadFile("notlink"); err != nil || string(b) != "retain" {
		t.Fatalf("regular file changed %q %v", b, err)
	}
	for _, path := range []string{filepath.Join(outside, "absent"), filepath.Join(base, "known", "absent"), filepath.Join(base, "versions", "new")} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("unexpected filesystem side effect: %v", err)
		}
	}
	entries, err := fs.ReadDir(root.FS(), "versions")
	if err != nil || len(entries) != 0 {
		t.Fatalf("unexpected residual stage %v %v", entries, err)
	}
}

func TestPromotersSerializedByRootLock(t *testing.T) {
	root := openTestRoot(t, t.TempDir())
	for _, name := range []string{"initial", "a", "b"} {
		if err := root.Mkdir(name, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := AcquireDirLockAt(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PromoteLink(root, "current", "initial", ""); err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, target := range []string{"a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				lock, err := AcquireDirLockAt(root)
				if errors.Is(err, ErrLocked) {
					select {
					case <-t.Context().Done():
						results <- t.Context().Err()
						return
					case <-time.After(time.Millisecond):
					}
					continue
				}
				if err != nil {
					results <- err
					return
				}
				_, err = PromoteLink(root, "current", target, "initial")
				_ = lock.Release()
				results <- err
				return
			}
		}()
	}
	wg.Wait()
	close(results)
	success, conflict := 0, 0
	for err := range results {
		switch {
		case err == nil:
			success++
		case errors.Is(err, ErrLinkConflict):
			conflict++
		default:
			t.Fatal(err)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("success=%d stale=%d", success, conflict)
	}
}

// openCurrentRootForTest opens the active "current/." generation directory.
// On Darwin/APFS, os.Root.OpenRoot("current/.") resolves the symlink across
// two syscalls: openat(O_NOFOLLOW|O_DIRECTORY) returns ENOTDIR, and then
// os.checkSymlink calls readlinkat. When PromoteLink concurrently replaces
// "current" via renameat, a narrow APFS vnode/namecache window can cause
// readlinkat to fail transiently, which os.checkSymlink masks back to ENOTDIR.
// Retry only that bounded Darwin window; persistent errors still fail, and the
// post-flip verification below performs a direct open with no retry.
func openCurrentRootForTest(root *os.Root) (*os.Root, error) {
	const maxDarwinAttempts = 8
	attempts := 1
	if runtime.GOOS == "darwin" {
		attempts = maxDarwinAttempts
	}
	var (
		gen *os.Root
		err error
	)
	for range attempts {
		gen, err = root.OpenRoot("current/.")
		if err == nil {
			return gen, nil
		}
		if runtime.GOOS != "darwin" || (!errors.Is(err, syscall.ENOTDIR) && !errors.Is(err, fs.ErrNotExist)) {
			return nil, err
		}
		runtime.Gosched()
	}
	return nil, err
}

func TestAtomicCurrentKeepsPairInOneGeneration(t *testing.T) {
	root := openTestRoot(t, t.TempDir())
	lock, err := AcquireDirLockAt(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	for _, gen := range []string{"one", "two"} {
		if err := StageDir(root, gen, []StagedFileSpec{
			{Name: "left", Data: []byte(gen), Perm: 0o600},
			{Name: "right", Data: []byte(gen), Perm: 0o600},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := PromoteLink(root, "current", "one", ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	failure := make(chan error, 1)
	defer func() {
		cancel()
		<-done
	}()
	go func() {
		defer close(done)
		previous, target := "one", "two"
		for range 30 {
			if ctx.Err() != nil {
				return
			}
			if _, err := PromoteLink(root, "current", target, previous); err != nil {
				failure <- err
				return
			}
			previous, target = target, previous
		}
	}()
	var reads int
	for {
		gen, err := openCurrentRootForTest(root)
		if err != nil {
			t.Fatal(err)
		}
		a, ea := ReadRegularAt(gen, "left", ReadPolicy{MaxBytes: 3, Permissions: OwnerOnly})
		b, eb := ReadRegularAt(gen, "right", ReadPolicy{MaxBytes: 3, Permissions: OwnerOnly})
		_ = gen.Close()
		if ea != nil || eb != nil || string(a) != string(b) {
			t.Fatalf("mixed generation %q %q (%v,%v)", a, b, ea, eb)
		}
		reads++
		select {
		case <-done:
			select {
			case err := <-failure:
				t.Fatal(err)
			default:
			}
			if reads < 1 {
				t.Fatal("no read during flips")
			}
			// At rest, a direct open without retries must succeed cleanly.
			finalGen, err := root.OpenRoot("current/.")
			if err != nil {
				t.Fatal(err)
			}
			a, ea := ReadRegularAt(finalGen, "left", ReadPolicy{MaxBytes: 3, Permissions: OwnerOnly})
			b, eb := ReadRegularAt(finalGen, "right", ReadPolicy{MaxBytes: 3, Permissions: OwnerOnly})
			_ = finalGen.Close()
			if ea != nil || eb != nil || string(a) != string(b) {
				t.Fatalf("final mixed generation %q %q (%v,%v)", a, b, ea, eb)
			}
			return
		default:
		}
	}
}

// Check the actual process-owned lock on the pinned directory inode, not an
// in-process mutex. The helper has no external resources or network use.
func TestDirLockAcrossProcesses(t *testing.T) {
	if dir := os.Getenv("FASTKIT_TEST_ROOT_LOCK_CHILD"); dir != "" {
		r, err := os.OpenRoot(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		lock, err := AcquireDirLockAt(r)
		if !errors.Is(err, ErrLocked) {
			_ = lock.Release()
			t.Fatalf("child obtained parent's lock: %v", err)
		}
		return
	}
	path := t.TempDir()
	root := openTestRoot(t, path)
	lock, err := AcquireDirLockAt(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDirLockAcrossProcesses$")
	cmd.Env = append(os.Environ(), "FASTKIT_TEST_ROOT_LOCK_CHILD="+path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child failed %v: %s", err, out)
	}
}
