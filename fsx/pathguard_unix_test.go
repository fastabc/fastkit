//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package fsx

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestFIFOPathsRejectedWithoutWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink("fifo", alias); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"read-leaf", func() error { _, err := ReadFileWithin(dir, "fifo", 16); return err }},
		{"read-root", func() error { _, err := ReadFileWithin(path, "child", 16); return err }},
		{"read-root-alias", func() error { _, err := ReadFileWithin(alias, "child", 16); return err }},
		{"lock-directory", func() error {
			lock, err := AcquireDirLock(path)
			_ = lock.Release()
			return err
		}},
		{"lock-directory-alias", func() error {
			lock, err := AcquireDirLock(alias)
			_ = lock.Release()
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- tc.run() }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("accepted FIFO")
				}
			case <-time.After(time.Second):
				// Release a blocked read on a failed implementation before
				// exiting the test. The fixture has no external resources.
				if f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
					_ = f.Close()
				}
				t.Fatal("FIFO open waited for a writer")
			}
		})
	}
}
