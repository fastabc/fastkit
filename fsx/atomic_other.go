//go:build !unix

package fsx

import (
	"errors"
	"os"
)

// SyncDir returns errors.ErrUnsupported on non-Unix platforms.
func SyncDir(string) error {
	return errors.ErrUnsupported
}

// SyncRootDir returns errors.ErrUnsupported on non-Unix platforms.
func SyncRootDir(root *os.Root) error {
	if root == nil {
		return os.ErrInvalid
	}
	return errors.ErrUnsupported
}

func syncDir(string) error {
	return errors.ErrUnsupported
}
