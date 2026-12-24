//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !windows

package fsx

import (
	"errors"
	"os"
)

func openDirLockFile(string) (*os.File, error) {
	return nil, errors.New("fsx: file locking is unsupported on this platform")
}

func lockFile(*os.File) error {
	return errors.New("fsx: file locking is unsupported on this platform")
}

func unlockFile(*os.File) error {
	return nil
}

func openRootDirLockFile(_ *os.Root) (*os.File, error) {
	return nil, errors.ErrUnsupported
}
