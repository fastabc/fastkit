//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package fsx

import (
	"errors"
	"os"
	"syscall"
)

func openDirLockFile(dir string) (*os.File, error) {
	// Force directory traversal (including for an allowed directory symlink)
	// before opening. A path swapped for a FIFO must not block on a writer,
	// and a regular file must never be mistaken for a directory-inode lock.
	f, err := os.OpenFile(directoryPath(dir), os.O_RDONLY|nonblock, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.IsDir() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, os.ErrInvalid
	}
	return f, nil
}

func lockFile(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrLocked
	}
	return err
}

func unlockFile(_ *os.File) error {
	return nil // closing the fd releases flock atomically
}

func openRootDirLockFile(root *os.Root) (*os.File, error) {
	return root.Open(".")
}
