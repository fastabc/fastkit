//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestProtectedReadModes(t *testing.T) {
	dir := t.TempDir()
	root := openTestRoot(t, dir)
	writeFixture(t, filepath.Join(dir, "value"), "data")
	for _, tt := range []struct {
		mode   os.FileMode
		policy PermissionPolicy
		ok     bool
	}{
		{0o600, OwnerOnly, true}, {0o400, OwnerOnly, true}, {0o640, OwnerOnly, false},
		{0o644, OwnerOnly, false}, {0o640, GroupReadable, true}, {0o440, GroupReadable, true},
		{0o644, GroupReadable, false}, {0o660, GroupReadable, false}, {0o644, OperatorManaged, true},
		{0o666, OperatorManaged, false}, {0o664, OperatorManaged, false},
	} {
		if err := os.Chmod(filepath.Join(dir, "value"), tt.mode); err != nil {
			t.Fatal(err)
		}
		b, err := ReadRegularAt(root, "value", ReadPolicy{MaxBytes: 4, Permissions: tt.policy})
		if (err == nil) != tt.ok || (!tt.ok && b != nil) {
			t.Errorf("mode=%o policy=%d got=%q err=%v", tt.mode, tt.policy, b, err)
		}
	}
	if err := os.Chmod(filepath.Join(dir, "value"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "unsafe"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "unsafe"), 0o777); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(dir, "unsafe", "secret"), "data")
	if b, err := ReadRegularAt(root, filepath.Join("unsafe", "secret"), ReadPolicy{MaxBytes: 4}); b != nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("unsafe descendant accepted %q %v", b, err)
	}
	if b, err := ReadProtectedFile(filepath.Join(dir, "unsafe", "secret"), ReadPolicy{MaxBytes: 4}); b != nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("unsafe absolute parent accepted %q %v", b, err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if b, err := ReadRegularAt(root, "value", ReadPolicy{MaxBytes: 4}); b != nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("unsafe root accepted %q %v", b, err)
	}
}

func TestProtectedReadConcurrentFIFOAndSymlinkSubstitutions(t *testing.T) {
	dir := t.TempDir()
	root := openTestRoot(t, dir)
	target := filepath.Join(dir, "value")
	swap := filepath.Join(dir, "swap")
	writeFixture(t, target, "good")
	writeFixture(t, filepath.Join(dir, "forbidden"), "bad!")
	// Static FIFO and nested-directory FIFO must return without a writer.
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	done := make(chan error, 1)
	go func() {
		for _, name := range []string{"fifo", filepath.Join("fifo", "value")} {
			if got, err := ReadRegularAt(root, name, ReadPolicy{MaxBytes: 4}); got != nil || err == nil {
				done <- errors.New("accepted FIFO")
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("protected FIFO read blocked")
	}
	finished := make(chan struct{})
	mutations := make(chan error, 1)
	go func() {
		defer close(finished)
		for i := 0; i < 300; i++ {
			if ctx.Err() != nil {
				return
			}
			var err error
			switch i % 4 {
			case 0:
				err = syscall.Mkfifo(swap, 0o600)
			case 1:
				err = os.Symlink("forbidden", swap)
			case 2:
				err = os.WriteFile(swap, []byte("bad!"), 0o600)
				if err == nil {
					err = os.Chmod(swap, 0o666)
				}
			case 3:
				err = os.WriteFile(swap, []byte("good"), 0o600)
			}
			if err == nil {
				err = os.Rename(swap, target)
			}
			if err != nil {
				mutations <- err
				return
			}
		}
	}()
	var wg sync.WaitGroup
	fail := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-finished:
					return
				case <-ctx.Done():
					return
				default:
				}
				b, err := ReadRegularAt(root, "value", ReadPolicy{MaxBytes: 4, Permissions: OwnerOnly})
				if err == nil && string(b) != "good" {
					fail <- errors.New("protected read returned an unsafe substituted value")
					return
				}
			}
		}()
	}
	readDone := make(chan struct{})
	go func() { wg.Wait(); close(readDone) }()
	select {
	case <-readDone:
	case <-time.After(8 * time.Second):
		t.Fatal("reader blocked during FIFO substitution")
	}
	select {
	case e := <-mutations:
		t.Fatal(e)
	default:
	}
	select {
	case e := <-fail:
		t.Fatal(e)
	default:
	}
}

func TestProtectedReadConcurrentDirectoryFIFO(t *testing.T) {
	dir := t.TempDir()
	root := openTestRoot(t, dir)
	child := filepath.Join(dir, "child")
	safe := filepath.Join(dir, "saved")
	if err := os.Mkdir(child, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(child, "value"), "good")
	mutationErr := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 150 {
			if t.Context().Err() != nil {
				return
			}
			if err := os.Rename(child, safe); err != nil {
				mutationErr <- err
				return
			}
			if err := syscall.Mkfifo(child, 0o600); err != nil {
				mutationErr <- err
				return
			}
			if err := os.Remove(child); err != nil {
				mutationErr <- err
				return
			}
			if err := os.Rename(safe, child); err != nil {
				mutationErr <- err
				return
			}
		}
	}()
	readDone := make(chan error, 1)
	go func() {
		for {
			select {
			case <-done:
				readDone <- nil
				return
			default:
			}
			b, err := ReadRegularAt(root, filepath.Join("child", "value"), ReadPolicy{MaxBytes: 4})
			if err == nil && string(b) != "good" {
				readDone <- errors.New("wrong nested content")
				return
			}
		}
	}()
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("directory FIFO swap blocked")
	}
	select {
	case err := <-mutationErr:
		t.Fatal(err)
	default:
	}
}
