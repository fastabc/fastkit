//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package fsx

import (
	"errors"
	"os"
	"syscall"
)

func openDirLockFile(dir string) (*os.File, error) {
	return os.Open(dir)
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
