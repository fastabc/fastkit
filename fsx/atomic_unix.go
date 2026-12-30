//go:build unix

package fsx

import (
	"errors"
	"os"
	"syscall"
)

// SyncDir flushes directory metadata for dir to durable storage on Unix.
func SyncDir(dir string) error {
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// SyncRootDir flushes directory metadata for a pinned *os.Root on Unix.
func SyncRootDir(root *os.Root) error {
	if root == nil {
		return os.ErrInvalid
	}
	return syncRootDirectory(root)
}

func syncDir(dir string) error {
	return SyncDir(dir)
}
